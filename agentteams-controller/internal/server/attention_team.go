package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	teamAttentionDefaultLimit = 200
	teamAttentionMaxLimit     = 1000
)

// teamAttentionNotified mirrors one TaskMeta `attention[].notification_log`
// entry in the row contract's camelCase shape (PR #1394 S4a). recipients /
// gaps are the #1495 additions; before that merge they are absent and the
// row reports empty lists.
type teamAttentionNotified struct {
	Sent            bool   `json:"sent"`
	RoomAccepted    bool   `json:"roomAccepted"`
	ChannelAccepted any    `json:"channelAccepted"`
	Recipients      []any  `json:"recipients"`
	Gaps            []any  `json:"gaps"`
	At              string `json:"at"`
}

// teamAttentionOption is one selectable answer (S0 options[], description
// optional and passed through verbatim).
type teamAttentionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

// teamAttentionRow is one inbox row (the frontend consumes this shape
// verbatim — #1394 S1). Pointer fields serialize as null when absent.
type teamAttentionRow struct {
	TaskID string `json:"taskId"`
	// EventID is the Matrix event id of the room message that raised the
	// record (null when the notification was withheld). It is part of the
	// row so (project, eventId) — the identity the docs promise — is
	// visible to the API/dashboard consumer: two records that differ only
	// in the stored event id must not serialize identically.
	EventID *string `json:"eventId"`
	TeamID  string  `json:"teamId"`

	Kind        string                 `json:"kind"`
	Question    string                 `json:"question"`
	Options     []teamAttentionOption  `json:"options"`
	RequestedAt string                 `json:"requestedAt"`
	TimeoutAt   string                 `json:"timeoutAt"`
	Overdue     bool                   `json:"overdue"`
	Resolved    bool                   `json:"resolved"`
	ResolvedVia *string                `json:"resolvedVia"`
	ResolvedBy  *string                `json:"resolvedBy"`
	ResolvedAt  *string                `json:"resolvedAt"`
	Resolution  *string                `json:"resolution"`
	Freeform    bool                   `json:"freeform"`
	Notified    *teamAttentionNotified `json:"notified"`
	RoomID      string                 `json:"roomId"`
	URL         string                 `json:"url"`
}

// GetTeamAttention reads questions directly from tasks in the authorized team.
// An older task without a plan can still have an unanswered human request.
func (h *TaskHandler) GetTeamAttention(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "team name is required")
		return
	}

	var tm v1beta1.Team
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &tm); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, "team not found")
			return
		}
		writeK8sError(w, "get team attention", err)
		return
	}
	effective := tm.Spec.EffectiveTeamName(tm.Name)
	caller := authpkg.CallerFromContext(r.Context())
	if err := h.checkTaskTeamAccess(caller, effective, map[string]string{tm.Name: effective}); err != nil {
		// Same policy as GetTeam: hide an out-of-scope team behind a 404 so
		// a scoped caller cannot probe team existence.
		httputil.WriteError(w, http.StatusNotFound, "team not found")
		return
	}

	status := strings.TrimSpace(r.URL.Query().Get("status"))
	switch status {
	case "":
		status = "open"
	case "open", "overdue", "resolved", "all":
	default:
		httputil.WriteError(w, http.StatusBadRequest, "status must be one of open, overdue, resolved, all")
		return
	}
	limit := teamAttentionDefaultLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			httputil.WriteError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		if n > teamAttentionMaxLimit {
			httputil.WriteError(w, http.StatusBadRequest, "limit must be at most 1000")
			return
		}
		limit = n
	}

	now := time.Now().UTC()
	rows := make([]teamAttentionRow, 0)
	skipped := 0
	seen := map[string]bool{}
	teams := []string{effective}
	if effective != tm.Name {
		teams = append(teams, tm.Name)
	}
	for _, scope := range teams {
		prefix := "teams/" + scope + "/shared/tasks/"
		entries, err := h.oss.ListObjects(r.Context(), prefix)
		if err != nil {
			writeStorageUnavailable(w)
			return
		}
		for _, dir := range entries {
			id := strings.TrimSuffix(strings.TrimSuffix(dir, "meta.json"), "/")
			if !isSafeTaskID(id) || seen[id] || (dir != id+"/" && dir != id+"/meta.json") {
				continue
			}
			data, err := h.oss.GetObject(r.Context(), prefix+id+"/meta.json")
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			var raw map[string]any
			if err != nil || json.Unmarshal(data, &raw) != nil || coordinationString(raw, "task_id") != id {
				skipped++
				continue
			}
			if owner := coordinationString(raw, "team_id"); owner != "" && owner != tm.Name && owner != effective {
				skipped++
				continue
			}
			seen[id] = true
			if raw["deleted"] == true || coordinationString(raw, "deleted_at") != "" {
				continue
			}
			rows = append(rows, taskAttentionRows(raw, tm.Name, id, now)...)
		}
	}
	filtered := filterTeamAttentionRows(rows, status, now)
	sortTeamAttentionRows(filtered, status)
	// `limit` is applied last, after every object of the team has been
	// read: it caps returned rows, never the object-store work (the read
	// fan-out is pinned by BenchmarkGetTeamAttention).
	truncated := len(filtered) > limit
	if truncated {
		filtered = filtered[:limit]
	}

	if skipped > 0 {
		w.Header().Set("X-Attention-Skipped", strconv.Itoa(skipped))
	}
	if truncated {
		w.Header().Set("X-Attention-Truncated", "1")
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"team_id":   name,
		"items":     filtered,
		"count":     len(filtered),
		"truncated": truncated,
	})
}

func taskAttentionRows(raw map[string]any, team, taskID string, now time.Time) []teamAttentionRow {
	list, _ := raw["attention"].([]any)
	roomID := str(raw["room_id"])
	if roomID == "" {
		roomID = str(raw["roomId"])
	}

	rows := make([]teamAttentionRow, 0, len(list))
	for _, entry := range list {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		timeoutAt := str(m["timeoutAt"])
		if timeoutAt == "" {
			timeoutAt = str(m["expiresAt"])
		}
		resolved := m["resolved"] == true
		overdue := !resolved && attentionOverdue(timeoutAt, now)
		row := teamAttentionRow{
			TaskID:  taskID,
			EventID: optionalString(m["eventId"]),
			TeamID:  team,

			Kind:        str(m["kind"]),
			Question:    str(m["question"]),
			Options:     teamAttentionOptions(m["options"]),
			RequestedAt: str(m["requestedAt"]),
			TimeoutAt:   timeoutAt,
			Overdue:     overdue,
			Resolved:    resolved,
			ResolvedVia: optionalString(m["resolvedVia"]),
			ResolvedBy:  optionalString(m["resolvedBy"]),
			ResolvedAt:  optionalString(m["resolvedAt"]),
			Resolution:  optionalString(m["resolution"]),
			Freeform:    m["freeform"] == true,
			Notified:    teamAttentionNotifiedFrom(m["notification_log"]),
			RoomID:      roomID,
			URL:         "/tasks/" + taskID,
		}
		if sub := str(m["submissionId"]); row.Kind == "approval" && sub != "" && sub == str(raw["submission_id"]) {
			// Older executions retired the Matrix card but left the inbox entry open.
			review := coordinationMap(raw, "task_review")
			if !row.Resolved && raw["status"] == "revision" && review["submissionId"] == sub && review["accepted"] == false {
				row.Resolved, row.Overdue = true, false
				row.ResolvedVia, row.ResolvedAt = optionalString("superseded"), optionalString(raw["reviewed_at"])
			}
			card := coordinationMap(coordinationMap(coordinationMap(raw, "task_notifications"), "submitted"), "review_card")
			if row.EventID == nil && roomID != "" && card["room_id"] == roomID && card["submission_id"] == sub {
				row.EventID = optionalString(card["event_id"])
			}
			if title := str(raw["title"]); title != "" && row.Question == reviewApprovalQuestion {
				row.Question = "请确认是否允许队长验收「" + title + "」并继续后续步骤。"
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// attentionOverdue reports whether a stored deadline is strictly in the
// past. A missing or unparseable deadline is never overdue (S1: the boolean
// is derived from `timeoutAt`, equality does not count).
func attentionOverdue(timeoutAt string, now time.Time) bool {
	timeoutAt = strings.TrimSpace(timeoutAt)
	if timeoutAt == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, timeoutAt)
	if err != nil {
		return false
	}
	return t.Before(now)
}

// teamAttentionOptions coerces the optional S0 options list; the row always
// carries an array (empty when the record has none).
func teamAttentionOptions(v any) []teamAttentionOption {
	out := make([]teamAttentionOption, 0)
	list, ok := v.([]any)
	if !ok {
		return out
	}
	for _, entry := range list {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, teamAttentionOption{
			ID:          str(m["id"]),
			Label:       str(m["label"]),
			Description: str(m["description"]),
		})
	}
	return out
}

// teamAttentionNotifiedFrom picks the newest notification_log entry (the
// largest attempt; later entries win a tie) and maps it to the row shape.
// `channel_accepted` is passed through verbatim and is never inferred from
// room acceptance (S4a contract). No entries -> nil (the row reports null).
func teamAttentionNotifiedFrom(v any) *teamAttentionNotified {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	var best map[string]any
	bestAttempt := -1
	for _, entry := range list {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		attempt := intFromAny(m["attempt"])
		if best == nil || attempt >= bestAttempt {
			best = m
			bestAttempt = attempt
		}
	}
	if best == nil {
		return nil
	}
	sent, hasSent := best["sent"].(bool)
	if !hasSent {
		sent = best["room_accepted"] == true
	}
	return &teamAttentionNotified{
		Sent:            sent,
		RoomAccepted:    best["room_accepted"] == true,
		ChannelAccepted: best["channel_accepted"],
		Recipients:      anyList(best["recipients"]),
		Gaps:            anyList(best["gaps"]),
		At:              str(best["ts"]),
	}
}

// anyList returns the stored list as-is, or an empty slice when absent.
func anyList(v any) []any {
	if list, ok := v.([]any); ok && list != nil {
		return list
	}
	return []any{}
}

// filterTeamAttentionRows applies the status filter (open = pending and not
// yet overdue; overdue = pending and past its deadline).
func filterTeamAttentionRows(rows []teamAttentionRow, status string, now time.Time) []teamAttentionRow {
	out := make([]teamAttentionRow, 0, len(rows))
	for _, row := range rows {
		switch status {
		case "all":
			out = append(out, row)
		case "resolved":
			if row.Resolved {
				out = append(out, row)
			}
		case "overdue":
			if row.Overdue {
				out = append(out, row)
			}
		default: // open
			if !row.Resolved && !row.Overdue {
				out = append(out, row)
			}
		}
	}
	return out
}

// sortTeamAttentionRows orders the inbox by urgency: the overdue view is a
// deadline queue (soonest deadline first); every other view is
// newest-requested first, with stable tie-breakers so a re-read is byte
// identical.
func sortTeamAttentionRows(rows []teamAttentionRow, status string) {
	if status == "overdue" {
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].TimeoutAt != rows[j].TimeoutAt {
				return rows[i].TimeoutAt < rows[j].TimeoutAt
			}
			return teamAttentionRowLess(rows[i], rows[j])
		})
		return
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].RequestedAt != rows[j].RequestedAt {
			return rows[i].RequestedAt > rows[j].RequestedAt
		}
		return teamAttentionRowLess(rows[i], rows[j])
	})
}

// teamAttentionRowLess is the deterministic tie-breaker shared by both
// orders (task, kind, attempt, then question).
func teamAttentionRowLess(a, b teamAttentionRow) bool {
	if a.TaskID != b.TaskID {
		return a.TaskID < b.TaskID
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	return a.Question < b.Question
}

// optionalString returns the stored string as a pointer (null when absent)
// so resolved provenance is explicit on the wire.
func optionalString(v any) *string {
	s, ok := v.(string)
	if !ok || s == "" {
		return nil
	}
	return &s
}

func intFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	}
	return 0
}
