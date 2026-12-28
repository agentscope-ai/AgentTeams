package task

import (
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// L1 project event feed (design-flow event surface on cutover stacks).
//
// The controller-local GET /api/v1/projects/{id}/events reads the legacy
// plane's task-transition ledger; on a data-plane-cutover stack the
// service-plane project's transitions live in task_events instead. This
// endpoint serves that feed in the controller-local response shape
// (project_id + events[] + next_cursor + cursor_expired), so the
// workbench contract is unchanged on either plane and the controller's
// service-first cutover (server.GetProjectEvents) can serve the bytes
// verbatim.
//
// Cursor contract: an unpadded base64url string "v1\x00<row-id>" naming
// the last served row's auto-increment primary key; the next page
// resumes strictly after it. The ledger is append-only (idempotent
// writers), so the anchor never reorders. A well-formed cursor of a
// foreign or legacy format (the controller-local content-tuple format)
// cannot be decoded here and is answered cursor_expired, mirroring the
// local endpoint's reset-on-unidentifiable-cursor behavior: the client
// discards the cursor and re-fetches from the start.

const (
	projectEventsCursorVersion = "v1"
	projectEventsDefaultLimit  = 50
	projectEventsMaxLimit      = 200
)

type projectEventItem struct {
	Ts     string `json:"ts"`
	TaskID string `json:"task_id"`
	From   string `json:"from"`
	To     string `json:"to"`
	Actor  string `json:"actor,omitempty"`
	Action string `json:"action"`
	Seq    int64  `json:"seq,omitempty"`
}

type projectEventsFeedResponse struct {
	ProjectID     string             `json:"project_id"`
	Events        []projectEventItem `json:"events"`
	NextCursor    string             `json:"next_cursor,omitempty"`
	CursorExpired bool               `json:"cursor_expired,omitempty"`
}

func encodeProjectEventsCursor(rowID int64) string {
	return base64.RawURLEncoding.EncodeToString(
		[]byte(projectEventsCursorVersion + "\x00" + strconv.FormatInt(rowID, 10)))
}

func decodeProjectEventsCursor(raw string) (int64, bool) {
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return 0, false
	}
	parts := strings.SplitN(string(data), "\x00", 2)
	if len(parts) != 2 || parts[0] != projectEventsCursorVersion {
		return 0, false
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || id < 0 {
		return 0, false
	}
	return id, true
}

// getProjectEvents handles GET /internal/v1/projects/{uid}/events.
//
// Query: limit (1..200, default 50), cursor (opaque, see above). The
// path segment is the project UID or key (GetProjectByRef resolves
// both), mirroring getProjectRooms. Reads are project-ACL-gated with
// the hiding contract: a denied read of an existing project is
// indistinguishable from a missing one (404 not_found).
func (h *Handler) getProjectEvents(w http.ResponseWriter, r *http.Request) {
	ref := strings.TrimSpace(r.PathValue("uid"))
	if ref == "" {
		writeTaskError(w, invalidRequest("task: events requires a project uid or key"))
		return
	}
	p, err := h.Store.GetProjectByRef(r.Context(), ref, CallerProjectRefScope(CallerFromRequest(r)))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if h.ACL != nil {
		if err := h.ACL.Authorize(r.Context(), p.UID, CallerFromRequest(r), false); err != nil {
			if errors.Is(err, ErrForbidden) {
				writeTaskError(w, ErrProjectNotFound)
				return
			}
			writeTaskError(w, err)
			return
		}
	}

	limit := projectEventsDefaultLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, perr := strconv.Atoi(raw)
		if perr != nil || n < 1 {
			writeTaskError(w, invalidRequest("task: limit must be a positive integer"))
			return
		}
		limit = n
	}
	if limit > projectEventsMaxLimit {
		limit = projectEventsMaxLimit
	}

	cursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	if cursor != "" {
		id, ok := decodeProjectEventsCursor(cursor)
		if !ok {
			// Foreign or legacy-format cursor: explicit reset, same
			// answer shape as the local endpoint's pre-seq handling.
			writeJSON(w, http.StatusOK, projectEventsFeedResponse{
				ProjectID: p.UID, Events: []projectEventItem{}, CursorExpired: true,
			})
			return
		}
		rows, ferr := h.Store.ProjectEventFeed(r.Context(), p.UID, id, limit+1)
		if ferr != nil {
			writeTaskError(w, ferr)
			return
		}
		h.serveProjectEventFeed(w, p.UID, rows, limit)
		return
	}

	rows, ferr := h.Store.ProjectEventFeed(r.Context(), p.UID, 0, limit+1)
	if ferr != nil {
		writeTaskError(w, ferr)
		return
	}
	h.serveProjectEventFeed(w, p.UID, rows, limit)
}

// serveProjectEventFeed maps write-ordered rows onto the controller
// contract shape. A page that fetched limit+1 rows has more behind it:
// the cursor anchors the last served row.
func (h *Handler) serveProjectEventFeed(w http.ResponseWriter, projectUID string, rows []ProjectEventRow, limit int) {
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	resp := projectEventsFeedResponse{ProjectID: projectUID, Events: make([]projectEventItem, 0, len(rows))}
	for _, row := range rows {
		action := row.Action
		if action == "" {
			action = row.Kind
		}
		resp.Events = append(resp.Events, projectEventItem{
			Ts:     row.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
			TaskID: row.TaskID,
			From:   row.FromStatus,
			To:     row.ToStatus,
			Actor:  row.ActorID,
			Action: action,
			Seq:    row.Seq,
		})
	}
	if hasMore {
		resp.NextCursor = encodeProjectEventsCursor(rows[len(rows)-1].ID)
	}
	writeJSON(w, http.StatusOK, resp)
}
