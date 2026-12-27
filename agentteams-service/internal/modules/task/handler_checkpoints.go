package task

import (
	"net/http"
	"strings"
)

func (h *Handler) createTaskCheckpoint(w http.ResponseWriter, r *http.Request) {
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), true); err != nil {
		writeTaskError(w, err)
		return
	}
	var body struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeBody(r, &body); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	cp, err := h.Store.CreateCheckpoint(r.Context(), r.PathValue("id"), body.Kind, body.Name, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"checkpoint_id": cp.CheckpointID, "seq": cp.Seq, "kind": cp.Kind, "name": cp.Name, "state_hash": cp.StateHash, "created_at": cp.CreatedAt})
}

func (h *Handler) getTaskCheckpoint(w http.ResponseWriter, r *http.Request) {
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), false); err != nil {
		writeTaskError(w, err)
		return
	}
	cp, err := h.Store.GetCheckpoint(r.Context(), r.PathValue("id"), r.PathValue("cid"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"checkpoint_id": cp.CheckpointID, "seq": cp.Seq, "kind": cp.Kind, "name": cp.Name, "state_hash": cp.StateHash, "state": cp.State, "pinned": cp.Pinned, "created_at": cp.CreatedAt})
}

// The wildcard captures the ":restore" suffix (canonical 21/26 path form).
// dry-run and execute share the planner; the response carries the
// RestorePlan (kind field_only/resume/reopen/blocked). If-Match sets the
// CAS version (409 conflict_version on mismatch).
func (h *Handler) restoreTaskCheckpoint(w http.ResponseWriter, r *http.Request) {
	if rejectExternalActor(w, r) {
		return
	}
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), true); err != nil {
		writeTaskError(w, err)
		return
	}
	cpid := strings.TrimSuffix(r.PathValue("cid"), ":restore")
	if cpid == r.PathValue("cid") {
		writeTaskError(w, invalidRequest("task: use /tasks/{id}/checkpoints/{cid}:restore"))
		return
	}
	expectedVersion, err := parseIfMatch(r)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	var body struct {
		DryRun     bool   `json:"dry_run"`
		ApprovalID string `json:"approval_id"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeBody(r, &body); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	plan, t, err := h.Store.RestoreCheckpoint(r.Context(), r.PathValue("id"), cpid, body.ApprovalID, expectedVersion, body.DryRun, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if body.DryRun {
		// Keep the pre- top-level fields for existing clients while
		// exposing the full planner result under plan.
		writeJSON(w, http.StatusOK, map[string]any{
			"dry_run": true, "checkpoint_id": cpid,
			"from_status": plan.From, "to_status": plan.To, "kind": plan.Kind,
			"changed": plan.FieldChanges, "version": t.Version, "plan": plan,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"restore": plan, "task": toView(t)})
}

// reopenTask serves POST /tasks/{id}/reopen : reopens a terminal
// task as a new attempt from a checkpoint (latest when checkpoint_id is
// empty). Requires an approved "reopen" approval (reviewer/lead);
// If-Match sets the CAS version.
func (h *Handler) reopenTask(w http.ResponseWriter, r *http.Request) {
	if rejectExternalActor(w, r) {
		return
	}
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), true); err != nil {
		writeTaskError(w, err)
		return
	}
	expectedVersion, err := parseIfMatch(r)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	var body struct {
		CheckpointID string `json:"checkpoint_id"`
		ApprovalID   string `json:"approval_id"`
		Reason       string `json:"reason"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeBody(r, &body); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	plan, t, err := h.Store.ReopenTask(r.Context(), r.PathValue("id"), body.CheckpointID, body.ApprovalID, body.Reason, expectedVersion, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reopen": plan, "task": toView(t)})
}
