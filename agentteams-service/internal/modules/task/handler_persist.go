package task

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// Persist handlers (upstream #2095) and the task/v1 alias actions that
// map onto the canonical store. `paused` is derived in toView; these
// handlers never write a paused state.

// setPersist serves POST /tasks/{id}/persist. If-Match (decimal version)
// is required, mirroring the meta-commit CAS; a missing header is 428.
func (h *Handler) setPersist(w http.ResponseWriter, r *http.Request) {
	var in PersistInput
	if err := decodeBodyLimit(r, &in, 16384); err != nil {
		writeTaskError(w, err)
		return
	}
	v := strings.TrimSpace(r.Header.Get("If-Match"))
	if v == "" {
		// Clearing (mode=off) is idempotent and safe without a version
		// precondition: the legacy controller handler accepted it, and the
		// cutover gateway forwards caller requests verbatim.
		if in.Mode != "off" {
			writeJSON(w, http.StatusPreconditionRequired, map[string]string{
				"code":    "precondition_required",
					"message": "If-Match with the task version is required",
				})
			return
		}
		t, err := h.Store.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			writeTaskError(w, err)
			return
		}
		v = strconv.FormatInt(t.Version, 10)
	}
	expectedVersion, err := strconv.ParseInt(strings.Trim(v, `"`), 10, 64)
	if err != nil || expectedVersion < 0 {
		writeTaskError(w, invalidRequest("task: invalid If-Match"))
		return
	}
	c := CallerFromRequest(r)
	actor := actorOf(r)
	if !persistActorAllowed(c, actor) {
		writeTaskError(w, ErrForbidden)
		return
	}
	if in.Mode == "observe" && !isTeamLeaderActor(c) {
		writeTaskError(w, ErrForbidden)
		return
	}
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), true); err != nil {
		writeTaskError(w, err)
		return
	}
	t, err := h.Store.SetPersist(r.Context(), r.PathValue("id"), in, actor, expectedVersion)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toView(t))
}

// persistActorAllowed mirrors upstream: Leader, Human or Admin (system).
func persistActorAllowed(c Caller, a Actor) bool {
	if a.Human || c.IsAdmin() || c.ActorType == "human" {
		return true
	}
	return isTeamLeaderActor(c)
}

// activePersist serves GET /tasks/persist/active (upstream ActivePersist):
// runnable watches only, as {id, persist} entries. The internal face is
// gateway-authenticated; upstream's leader-team scoping has no service
// equivalent yet (documented gap).
func (h *Handler) activePersist(w http.ResponseWriter, r *http.Request) {
	if CallerFromRequest(r).ActorType != "leader" {
		writeTaskError(w, ErrForbidden)
		return
	}
	tasks, err := h.Store.ActivePersist(r.Context())
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, map[string]any{"id": t.ID, "persist": persistViewRaw(t.PersistJSON, h.Store.now())})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": out})
}

// planTask serves POST /tasks/{id}/plan (task/v1): store the plan document
// under metadata_json.task_plan under a version CAS.
func (h *Handler) planTask(w http.ResponseWriter, r *http.Request) {
	expectedVersion, err := parseIfMatch(r)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	var body struct {
		Plan json.RawMessage `json:"plan"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	if len(body.Plan) == 0 {
		writeTaskError(w, invalidRequest("task: plan: plan document is required"))
		return
	}
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), true); err != nil {
		writeTaskError(w, err)
		return
	}
	t, err := h.Store.CommitTaskPlan(r.Context(), r.PathValue("id"), body.Plan, expectedVersion, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, transitionResponseFor(t, "plan"))
}

// amendTask serves POST /tasks/{id}/amend (task/v1): title/description/
// priority under a version CAS, no status edge.
func (h *Handler) amendTask(w http.ResponseWriter, r *http.Request) {
	expectedVersion, err := parseIfMatch(r)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	var body struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Priority    *int   `json:"priority"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), true); err != nil {
		writeTaskError(w, err)
		return
	}
	t, err := h.Store.AmendTask(r.Context(), r.PathValue("id"), body.Title, body.Description, body.Priority, expectedVersion, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, transitionResponseFor(t, "amend"))
}

// reworkTask serves POST /tasks/{id}/rework (task/v1): submitted -> revision
// with a required reason, persist-fenced (Store.Transition ActionReject).
func (h *Handler) reworkTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeBody(r, &body); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	if strings.TrimSpace(body.Reason) == "" {
		writeTaskError(w, invalidRequest("task: rework requires a reason"))
		return
	}
	or, err := parseIfMatch(r)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), true); err != nil {
		writeTaskError(w, err)
		return
	}
	t, err := h.Store.Transition(r.Context(), r.PathValue("id"), ActionReject, actorOf(r), TransitionOpts{ExpectedVersion: or, Reason: body.Reason, ProtocolEnforce: h.ProtocolEnforce})
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, transitionResponseFor(t, "rework"))
}

// forceFinishTask serves POST /tasks/{id}/force_finish (task/v1): the
// complete edge with a required force_finish_reason.
func (h *Handler) forceFinishTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Report               string   `json:"report"`
		Artifacts            []string `json:"artifacts"`
		ForceFinishReason    string   `json:"force_finish_reason"`
		ForceFinishReasonAlt string   `json:"forceFinishReason"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeBody(r, &body); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	reason := body.ForceFinishReason
	if reason == "" {
		reason = body.ForceFinishReasonAlt
	}
	if strings.TrimSpace(reason) == "" {
		writeTaskError(w, invalidRequest("task: force_finish requires force_finish_reason"))
		return
	}
	if strings.TrimSpace(body.Report) == "" {
		writeTaskError(w, invalidRequest("task: complete requires a final report"))
		return
	}
	or, err := parseIfMatch(r)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), true); err != nil {
		writeTaskError(w, err)
		return
	}
	if !workerTaskCommandAllowed(actorOf(r).Type, "complete") {
		writeTaskError(w, ErrForbidden)
		return
	}
	t, err := h.Store.Transition(r.Context(), r.PathValue("id"), ActionComplete, actorOf(r), TransitionOpts{ExpectedVersion: or, Report: body.Report, Artifacts: body.Artifacts, ForceFinishReason: reason, ProtocolEnforce: h.ProtocolEnforce})
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, transitionResponseFor(t, "force_finish"))
}

// getArtifactByID serves GET /tasks/{id}/files/{artifact_id} (task/v1
// files_get/files_read alias of the artifacts store).
func (h *Handler) getArtifactByID(w http.ResponseWriter, r *http.Request) {
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), false); err != nil {
		writeTaskError(w, err)
		return
	}
	list, err := h.Store.Artifacts(r.Context(), r.PathValue("id"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	want := r.PathValue("artifact_id")
	for _, a := range list {
		if a.ArtifactID == want || a.Name == want {
			writeJSON(w, http.StatusOK, a)
			return
		}
	}
	writeTaskError(w, ErrNotFound)
}
