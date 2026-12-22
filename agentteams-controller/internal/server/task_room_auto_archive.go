package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const archiveDaysEnv = "AGENTTEAMS_TASK_ROOM_AUTO_ARCHIVE_DAYS"

func archiveWindow(value string) (time.Duration, error) {
	if value == "" {
		value = "15"
	}
	days, err := strconv.Atoi(value)
	// The restore audit query spans at most 366 calendar dates.
	if err != nil || days < 0 || days > 365 {
		return 0, fmt.Errorf("%s must be between 0 and 365", archiveDaysEnv)
	}
	return time.Duration(days) * 24 * time.Hour, nil
}

func (h *TaskRoomArchiveHandler) runAutoArchive(ctx context.Context) {
	window, err := archiveWindow(os.Getenv(archiveDaysEnv))
	if err != nil {
		log.FromContext(ctx).Error(err, "Task room auto-archive disabled")
		return
	}
	if window == 0 || h.deps.OSS == nil || h.deps.MatrixClient == nil || h.deps.MatrixConfig.ServerURL == "" {
		return
	}
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if err := h.archiveIdleRooms(ctx, time.Now(), window); err != nil && ctx.Err() == nil {
				log.FromContext(ctx).Error(err, "Task room auto-archive scan failed")
			}
			timer.Reset(24 * time.Hour)
		}
	}
}

func (h *TaskRoomArchiveHandler) archiveIdleRooms(ctx context.Context, now time.Time, window time.Duration) error {
	teams, err := h.teams(ctx)
	if err != nil {
		return err
	}
	scopes := map[string]string{"": ""}
	for _, team := range teams {
		if h.deps.ControllerName != "" && team.Labels[v1beta1.LabelController] != h.deps.ControllerName {
			continue
		}
		name := team.Spec.EffectiveTeamName(team.Name)
		if coordinationStorageTeamSafe(name) {
			scopes[name] = team.Name
		}
	}
	cutoff := now.Add(-window)
	// A restore starts a grace period even when there are no new messages.
	history, err := audit.NewQuery(h.deps.OSS).List(ctx, audit.QueryOptions{Kind: "task_room_unarchive", From: cutoff, To: now, Limit: 100000})
	if err != nil {
		return err
	}
	if history.NextCursor != nil {
		return errors.New("incomplete task room restore history")
	}
	restored := map[string]bool{}
	h.restoreMu.Lock()
	for room, when := range h.restores {
		if !when.After(cutoff) {
			delete(h.restores, room)
		}
	}
	h.restoreMu.Unlock()
	for _, e := range history.Events {
		if e.Action == "task_room_unarchive" && e.When.After(cutoff) {
			restored[e.Target] = true
		}
	}
	var token string
	for team, cr := range scopes {
		root := "shared/tasks/"
		if team != "" {
			root = "teams/" + team + "/" + root
		}
		records, err := readRoomTasks(ctx, h.deps.OSS, root)
		if err != nil {
			log.FromContext(ctx).Error(err, "Skipping unreadable task scope", "team", team)
			continue
		}
		blocked := map[string]bool{}
		activeRooms := map[string]bool{}
		for id, t := range records {
			if id != t.ID || !roomTaskSettled(t, records) {
				blocked[t.MainID] = true
				blocked[id] = true
				activeRooms[strings.TrimPrefix(t.Room, "room:")] = true
			}
		}
		for id, t := range records {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			room := strings.TrimPrefix(t.Room, "room:")
			if t.Kind != "main" || t.Status != "completed" || blocked[id] || activeRooms[room] || restored[room] || !strings.HasPrefix(room, "!") {
				continue
			}
			if token == "" {
				token, err = h.adminToken(ctx)
				if err != nil {
					return err
				}
			}
			err := h.archiveIfIdle(ctx, token, room, team, cr, t, root+id+"/meta.json", cutoff)
			if err != nil {
				log.FromContext(ctx).Error(err, "Skipping task room auto-archive", "room", room)
			}
		}
	}
	return ctx.Err()
}

func (h *TaskRoomArchiveHandler) archiveIfIdle(ctx context.Context, token, room, team, cr string, task roomCleanupTask, key string, cutoff time.Time) error {
	status, body, err := h.request(ctx, token, http.MethodGet, taskRoomPath(room, "archive"))
	if err != nil {
		return err
	}
	var state struct {
		IsTask   bool           `json:"is_task_room"`
		Archived *bool          `json:"archived"`
		Meta     map[string]any `json:"room_meta"`
	}
	if status != 200 || json.Unmarshal(body, &state) != nil || state.Archived == nil {
		return fmt.Errorf("invalid archive status (HTTP %d)", status)
	}
	owner, ok := state.Meta["teamName"].(string)
	if !state.IsTask || *state.Archived || state.Meta["roomKind"] != "task_room" || state.Meta["taskId"] != task.ID || !ok || (owner != team && owner != cr) {
		return nil
	}
	// The initial storage listing can be old by the time this room is reached.
	raw, err := h.deps.OSS.GetObject(ctx, key)
	if err != nil {
		return err
	}
	var current roomCleanupTask
	if err := json.Unmarshal(raw, &current); err != nil {
		return err
	}
	if !reflect.DeepEqual(current, task) {
		return nil
	}
	idle, err := h.roomIdle(ctx, token, room, cutoff, task.CompletedAt)
	if err != nil || !idle {
		return err
	}

	// Serialize with manual restores that could have raced our audit snapshot.
	h.restoreMu.Lock()
	defer h.restoreMu.Unlock()
	if h.restores[room].After(cutoff) {
		return nil
	}
	status, _, err = h.changeRoom(ctx, token, "archive", audit.Event{Who: "task-room-auto-archive", Role: "admin", Target: room, TargetTeam: owner})
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("archive failed (HTTP %d)", status)
	}
	return nil
}

// Older adapters emit process notices without structured run blocks.
var processNotice = regexp.MustCompile(`(?i)^(thinking|reasoning|tool([ _](call|result))?|calling|invoking)([:：\s]|$)`)

func effectiveRoomMessage(content map[string]any) bool {
	if edit := coordinationMap(content, "m.new_content"); edit != nil {
		content = edit
	}
	for _, key := range []string{"org.agentteams.coordination", "org.agentteams.approval", "org.agentteams.system", "org.agentteams.heartbeat", "org.agentteams.presence"} {
		if _, ok := content[key]; ok {
			return false
		}
	}
	run := coordinationMap(content, "org.agentteams.run")
	blocks, _ := run["blocks"].([]any)
	for _, raw := range blocks {
		block, _ := raw.(map[string]any)
		switch block["type"] {
		case "tool_call", "tool_result", "thinking", "reasoning", "attachment":
			return true
		case "text":
			if strings.TrimSpace(coordinationString(block, "text")) != "" {
				return true
			}
		}
	}
	switch content["msgtype"] {
	case "m.notice":
		return processNotice.MatchString(strings.TrimSpace(coordinationString(content, "body")))
	case "m.text", "m.emote":
		return strings.TrimSpace(coordinationString(content, "body")) != ""
	case "m.file", "m.image", "m.audio", "m.video":
		return true
	}
	return false
}

func (h *TaskRoomArchiveHandler) roomIdle(ctx context.Context, token, room string, cutoff time.Time, completedAt string) (bool, error) {
	// Admin history works without joining the room. Keep edits visible, including
	// updates to streaming reasoning and tool blocks.
	path := "/_synapse/admin/v1/rooms/" + url.PathEscape(room) + "/messages?"
	query := url.Values{"dir": {"b"}, "limit": {"100"}, "filter": {`{"types":["m.room.message","m.room.encrypted"]}`}}
	for pages := 0; pages < 100; pages++ {
		status, data, err := h.request(ctx, token, http.MethodGet, path+query.Encode())
		if err != nil {
			return false, err
		}
		var page struct {
			Chunk []struct {
				Type    string         `json:"type"`
				TS      int64          `json:"origin_server_ts"`
				Content map[string]any `json:"content"`
			} `json:"chunk"`
			End string `json:"end"`
		}
		if status != 200 || json.Unmarshal(data, &page) != nil || page.Chunk == nil {
			return false, fmt.Errorf("invalid room history (HTTP %d)", status)
		}
		for _, e := range page.Chunk {
			if e.Type != "m.room.encrypted" && (e.Type != "m.room.message" || !effectiveRoomMessage(e.Content)) {
				continue
			}
			if e.TS <= 0 {
				return false, errors.New("missing room message timestamp")
			}
			return e.TS <= cutoff.UnixMilli(), nil
		}
		if page.End == "" {
			completed, err := time.Parse(time.RFC3339, completedAt)
			return err == nil && !completed.After(cutoff), err
		}
		if page.End == query.Get("from") {
			break
		}
		query.Set("from", page.End)
	}
	return false, errors.New("incomplete task room history")
}
