package main

// MFGraph module events — the artifacts discovery surface .
//
// The MFGraph module (M1.0a, module mode) has no list endpoints: the
// workbench cannot enumerate a project's workspaces or snapshots from the
// module API alone. The module does, however, record every structural
// change into ops.module_outbox (workspace_created / branch_created /
// commit_created / branch_updated, project scope), and this endpoint
// exposes that history per project — the kernel-verified claim
// (X-Atf-Project, HMAC-checked by the ClaimsVerifier middleware) scopes
// the query, so a caller can only read its own project's events.
//
// Route: GET /internal/v1/modules/mfgraph/events?limit=&before=
//   limit  — page size, default 50, max 200
//   before — keyset cursor (opaque numeric string, a module_outbox.id)
//
// The response events carry the envelope's data object verbatim; the
// workbench reconstructs workspace + head-snapshot state from the
// sequence (last commit_created / branch_updated per workspace gives the
// head snapshot).

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/opsqual"
)

type mfgraphEventView struct {
	EventID    string          `json:"event_id"`
	Kind       string          `json:"event_kind"`
	ProjectID  string          `json:"project_id"`
	OccurredAt string          `json:"occurred_at,omitempty"`
	ActorType  string          `json:"actor_type,omitempty"`
	ActorID    string          `json:"actor_id,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	Data       json.RawMessage `json:"data"`
}

type mfgraphEventsResponse struct {
	ProjectID  string             `json:"project_id"`
	Events     []mfgraphEventView `json:"events"`
	NextCursor string             `json:"next_cursor,omitempty"`
}

// mfgraphEventEnvelope mirrors the module's outbox payload envelope
// (docs/events.md: v / event_id / occurred_at / project_id / actor / data).
type mfgraphEventEnvelope struct {
	V          int    `json:"v"`
	EventID    string `json:"event_id"`
	OccurredAt string `json:"occurred_at"`
	ProjectID  string `json:"project_id"`
	Actor      *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	} `json:"actor"`
	Data json.RawMessage `json:"data"`
}

type mfgraphEventsHandler struct {
	db *sql.DB
}

func writeMfgraphEventError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": message})
}

func (h *mfgraphEventsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	project := r.Header.Get("X-Atf-Project")
	if project == "" {
		writeMfgraphEventError(w, http.StatusBadRequest, "invalid_request", "project context required (X-Atf-Project)")
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}
	query := "SELECT id, event_id, event_kind, payload_json, created_at FROM " +
		opsqual.Table("module_outbox") +
		" WHERE module = 'mfgraph' AND scope_kind = 'project' AND scope_id = ?"
	args := []any{project}
	if b := r.URL.Query().Get("before"); b != "" {
		if id, err := strconv.ParseInt(b, 10, 64); err == nil && id > 0 {
			query += " AND id < ?"
			args = append(args, id)
		}
	}
	query += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit+1)

	rows, err := h.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeMfgraphEventError(w, http.StatusInternalServerError, "internal", "query module events: "+err.Error())
		return
	}
	defer rows.Close()

	events := make([]mfgraphEventView, 0, limit)
	var cursorID int64
	for rows.Next() {
		var (
			id        int64
			eventID   string
			kind      string
			payload   []byte
			createdAt time.Time
		)
		if err := rows.Scan(&id, &eventID, &kind, &payload, &createdAt); err != nil {
			writeMfgraphEventError(w, http.StatusInternalServerError, "internal", "scan module event: "+err.Error())
			return
		}
		if len(events) < limit {
			cursorID = id
		}
		view := mfgraphEventView{
			EventID:   eventID,
			Kind:      kind,
			ProjectID: project,
			CreatedAt: createdAt.UTC(),
			Data:      json.RawMessage("null"),
		}
		var env mfgraphEventEnvelope
		if err := json.Unmarshal(payload, &env); err == nil {
			view.OccurredAt = env.OccurredAt
			if env.ProjectID != "" {
				view.ProjectID = env.ProjectID
			}
			if env.Actor != nil {
				view.ActorType = env.Actor.Type
				view.ActorID = env.Actor.ID
			}
			if len(env.Data) > 0 {
				view.Data = env.Data
			}
		}
		events = append(events, view)
	}
	if err := rows.Err(); err != nil {
		writeMfgraphEventError(w, http.StatusInternalServerError, "internal", "rows: "+err.Error())
		return
	}

	resp := mfgraphEventsResponse{ProjectID: project, Events: events}
	if len(events) == limit+1 {
		resp.Events = resp.Events[:limit]
		// cursorID is the last event actually returned; lastID would be the
		// extra row fetched to discover the next page and would be skipped by
		// the next `id < before` query.
		resp.NextCursor = strconv.FormatInt(cursorID, 10)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}
