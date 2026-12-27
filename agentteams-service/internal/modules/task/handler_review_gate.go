// A5 review-gate endpoints (13/30 §7). Capability mapping:
//
//	configure / start -> modify  (owner/lead/admin via A1 scope write)
//	vote              -> reviewer on the gate list, or admin
//	decide            -> admin only (escalated gates)
//	read              -> view    (A1 scope read)
package task

import (
	"encoding/json"
	"net/http"
)

func (h *Handler) setReviewGate(w http.ResponseWriter, r *http.Request) {
	if rejectExternalActor(w, r) {
		return
	}
	taskID := r.PathValue("id")
	if err := h.authorizeTask(r.Context(), r, taskID, true); err != nil {
		writeTaskError(w, err)
		return
	}
	var body struct {
		Reviewers []ReviewTarget `json:"reviewers"`
		MaxRounds int            `json:"max_review_rounds"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	if body.MaxRounds == 0 {
		body.MaxRounds = 3
	}
	t, err := h.Store.SetReviewGate(r.Context(), taskID, body.Reviewers, body.MaxRounds, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.gateView(t))
}

func (h *Handler) startReviewGate(w http.ResponseWriter, r *http.Request) {
	if rejectExternalActor(w, r) {
		return
	}
	taskID := r.PathValue("id")
	if err := h.authorizeTask(r.Context(), r, taskID, true); err != nil {
		writeTaskError(w, err)
		return
	}
	t, err := h.Store.StartReviewGate(r.Context(), taskID, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.gateView(t))
}

func (h *Handler) voteReviewGate(w http.ResponseWriter, r *http.Request) {
	if rejectExternalActor(w, r) {
		return
	}
	taskID := r.PathValue("id")
	c := CallerFromRequest(r)
	// The task must at least be readable (scope denial -> 404); the vote
	// right itself is the reviewer list or admin, checked in the store.
	if err := h.authorizeTask(r.Context(), r, taskID, false); err != nil {
		writeTaskError(w, err)
		return
	}
	var body struct {
		Verdict string `json:"verdict"`
		Note    string `json:"note"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	t, err := h.Store.CastReviewVote(r.Context(), taskID, body.Verdict, body.Note, actorOf(r), c.IsAdmin())
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.gateView(t))
}

func (h *Handler) decideReviewGate(w http.ResponseWriter, r *http.Request) {
	if rejectExternalActor(w, r) {
		return
	}
	taskID := r.PathValue("id")
	if !CallerFromRequest(r).IsAdmin() {
		writeTaskError(w, ErrForbidden)
		return
	}
	var body struct {
		Verdict string `json:"verdict"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	t, err := h.Store.DecideReviewGate(r.Context(), taskID, body.Verdict, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.gateView(t))
}

func (h *Handler) getReviewGate(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if err := h.authorizeTask(r.Context(), r, taskID, false); err != nil {
		writeTaskError(w, err)
		return
	}
	t, votes, err := h.Store.GetReviewGate(r.Context(), taskID)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	v := h.gateView(t)
	v["votes"] = votes
	writeJSON(w, http.StatusOK, v)
}

// gateView renders the gate state for endpoints and task views.
func (h *Handler) gateView(t *Task) map[string]any {
	reviewers := make([]ReviewTarget, 0, 2)
	_ = json.Unmarshal(t.ReviewersJSON, &reviewers)
	return map[string]any{
		"review_status":     t.ReviewStatus,
		"review_round":      t.ReviewRound,
		"max_review_rounds": t.MaxReviewRounds,
		"reviewers":         reviewers,
	}
}
