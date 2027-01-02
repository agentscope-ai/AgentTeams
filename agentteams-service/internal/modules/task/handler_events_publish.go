package task

import (
	"net/http"
	"strings"
)

// publishEvent serves POST /events: an external writer (the controller in
// dual-write mode) publishes one domain event into the transactional outbox so
// the notify publisher can route it.
func (h *Handler) publishEvent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		EventKind  string         `json:"event_kind"`
		ProjectUID string         `json:"project_uid"`
		TaskID     string         `json:"task_id"`
		Payload    map[string]any `json:"payload"`
		Source     string         `json:"source"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	body.EventKind = strings.TrimSpace(body.EventKind)
	body.ProjectUID = strings.TrimSpace(body.ProjectUID)
	if body.EventKind == "" || body.ProjectUID == "" {
		writeTaskError(w, ErrInvalidEventRequest)
		return
	}
	if _, err := h.Store.GetProject(r.Context(), body.ProjectUID); err != nil {
		writeTaskError(w, err)
		return
	}
	caller := CallerFromRequest(r)
	if h.ACL != nil && !caller.IsAdmin() {
		if err := h.ACL.Authorize(r.Context(), body.ProjectUID, caller, true); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	if tid := strings.TrimSpace(body.TaskID); tid != "" {
		task, err := h.Store.Get(r.Context(), tid)
		if err != nil {
			writeTaskError(w, err)
			return
		}
		if task.ProjectUID != body.ProjectUID {
			writeTaskError(w, ErrNotFound)
			return
		}
	}
	payload := map[string]any{"published_via": "event-api"}
	if src := strings.TrimSpace(body.Source); src != "" {
		payload["source"] = src
	}
	for k, v := range body.Payload {
		payload[k] = v
	}
	id, err := h.Store.PublishOutboxEvent(r.Context(), body.ProjectUID, strings.TrimSpace(body.TaskID), body.EventKind, payload, actorOf(r))
	if err != nil {
		if h.Log != nil {
			h.Log.Warn("publish outbox event failed", "event_kind", body.EventKind, "project_uid", body.ProjectUID, "err", err)
		}
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"event_id": id, "event_kind": body.EventKind, "accepted": true})
}
