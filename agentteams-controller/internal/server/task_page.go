package server

import (
	"context"
	"encoding/json"
	"fmt"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"net/http"
	"strconv"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"golang.org/x/sync/errgroup"
)

type taskQuery struct {
	mode        string
	from, limit int
}

func parseTaskQuery(r *http.Request) (taskQuery, error) {
	q := r.URL.Query()
	p := taskQuery{mode: q.Get("scope"), limit: 50}
	if p.mode == "" {
		p.mode = "active"
	}
	if p.mode != "active" && p.mode != "archived" && p.mode != "all" {
		return p, fmt.Errorf("scope must be active, archived or all")
	}
	for key, dest := range map[string]*int{"from": &p.from, "limit": &p.limit} {
		if !q.Has(key) {
			continue
		}
		n, err := strconv.Atoi(q.Get(key))
		if err != nil || n < 0 || (key == "limit" && (n < 1 || n > 200)) {
			return p, fmt.Errorf("from must be nonnegative and limit must be 1..200")
		}
		*dest = n
	}
	return p, nil
}

type roomLifecycle struct{ archived, deleted bool }

// Matrix lists only joined archives. Resolve unjoined rooms explicitly, once
// per room, never per execution node. Input has already passed caller scoping.
func (h *TaskRoomArchiveHandler) taskRoomStates(ctx context.Context, tasks []teamTask) (map[string]roomLifecycle, error) {
	states := map[string]roomLifecycle{}
	for _, t := range tasks {
		if t.RoomID != "" {
			states[strings.TrimPrefix(t.RoomID, "room:")] = roomLifecycle{}
		}
	}
	if len(states) == 0 {
		return states, nil
	}
	token, err := h.adminToken(ctx)
	if err != nil {
		return nil, err
	}
	get := func(path string, out any) error {
		code, body, e := h.request(ctx, token, http.MethodGet, path)
		if e != nil || code != 200 {
			return fmt.Errorf("room index unavailable: %d", code)
		}
		return json.Unmarshal(body, out)
	}
	var joined struct {
		IDs []string `json:"joined_rooms"`
	}
	if err = get("/_matrix/client/v3/joined_rooms", &joined); err != nil {
		return nil, err
	}
	var archived struct {
		Rooms []struct {
			ID string `json:"room_id"`
		} `json:"rooms"`
	}
	if err = get("/_matrix/client/unstable/org.agentteams/rooms/archived", &archived); err != nil {
		return nil, err
	}
	if joined.IDs == nil || archived.Rooms == nil {
		return nil, fmt.Errorf("incomplete room index")
	}
	known := map[string]bool{}
	for _, room := range joined.IDs {
		known[room] = true
	}
	for _, room := range archived.Rooms {
		if _, ok := states[room.ID]; ok {
			states[room.ID] = roomLifecycle{archived: true}
			known[room.ID] = true
		}
	}
	var missing []string
	for id := range states {
		if !known[id] {
			missing = append(missing, id)
		}
	}
	results := make([]roomLifecycle, len(missing))
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(6)
	for i, id := range missing {
		group.Go(func() error {
			status, body, e := h.request(gctx, token, http.MethodGet, taskRoomPath(id, "archive"))
			if e != nil {
				return e
			}
			var state struct {
				Archived *bool  `json:"archived"`
				Code     string `json:"errcode"`
			}
			if json.Unmarshal(body, &state) != nil {
				return fmt.Errorf("invalid room state")
			}
			if status == 404 && state.Code == "M_NOT_FOUND" {
				results[i].deleted = true
				return nil
			}
			if status != 200 || state.Archived == nil {
				return fmt.Errorf("room status unavailable: %d", status)
			}
			results[i].archived = *state.Archived
			return nil
		})
	}
	if err = group.Wait(); err != nil {
		return nil, err
	}
	for i, id := range missing {
		states[id] = results[i]
	}
	return states, nil
}

// Keep each main task and its executions together. Legacy project nodes
// without a main_task_id retain their own identity.
func (p taskQuery) page(tasks []teamTask, states map[string]roomLifecycle, skipped int) map[string]any {
	type key struct{ team, project, id string }
	type group struct {
		rows              []teamTask
		archived, deleted bool
	}
	groups := map[key]*group{}
	var ordered []*group
	for _, t := range tasks {
		id := t.MainTaskID
		if id == "" {
			id = t.TaskID
		}
		k := key{t.TeamID, t.ProjectID, id}
		g := groups[k]
		if g == nil {
			g = &group{}
			groups[k] = g
			ordered = append(ordered, g)
		}
		state := states[strings.TrimPrefix(t.RoomID, "room:")]
		if state.deleted || t.Deleted || t.Status == "deleted" {
			if t.MainTaskID == "" || t.TaskID == t.MainTaskID || state.deleted {
				g.deleted = true
			}
			continue
		}
		g.archived = g.archived || t.Archived || state.archived
		g.rows = append(g.rows, t)
	}
	total := 0
	rows := []teamTask{}
	for _, g := range ordered {
		if g.deleted || len(g.rows) == 0 || p.mode != "all" && (p.mode == "archived") != g.archived {
			continue
		}
		total++
		if total <= p.from || total-p.from > p.limit {
			continue
		}
		for _, row := range g.rows {
			row.Archived = g.archived
			rows = append(rows, row)
		}
	}
	more := total-p.from > p.limit
	var next any
	if more {
		next = p.from + p.limit
	}
	return map[string]any{"tasks": rows, "total": total, "from": p.from, "limit": p.limit, "has_more": more, "next_from": next, "complete": skipped == 0, "skipped_projects": skipped}
}

func (h *ProjectHandler) writeTaskPage(w http.ResponseWriter, r *http.Request, tasks []teamTask, skipped int) {
	p, err := parseTaskQuery(r)
	if err != nil {
		httputil.WriteError(w, 400, err.Error())
		return
	}
	var states map[string]roomLifecycle
	if h.archives != nil {
		if p.mode != "active" {
			teams, e := h.archives.teams(r.Context())
			if e != nil {
				writeError(w, 503, "team lookup unavailable")
				return
			}
			for i, t := range tasks {
				if t.Archived && t.MainTaskID == t.TaskID && t.RoomID == "" {
					_, tasks[i].CanArchive, tasks[i].CanDelete = taskRoomRights(authpkg.CallerFromContext(r.Context()), map[string]any{"roomKind": "task_room", "teamName": t.TeamID}, teams)
				}
			}
		}
		states, err = h.archives.taskRoomStates(r.Context(), tasks)
		if err != nil {
			httputil.WriteError(w, 503, "task room index unavailable")
			return
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	httputil.WriteJSON(w, 200, p.page(tasks, states, skipped))
}
