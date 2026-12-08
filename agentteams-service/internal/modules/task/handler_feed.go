package task

import (
	"net/http"
	"strconv"
	"strings"
)

func toLoopView(l *Loop) map[string]any {
	v := map[string]any{
		"id": l.ID, "team_uid": l.TeamUID, "project_uid": l.ProjectUID,
		"name": l.Name, "goal": l.Goal, "trigger": l.Trigger, "status": l.Status,
		"pause_sources": l.PauseSources, "max_iterations": l.MaxIterations,
		"current_iteration": l.CurrentIteration, "max_human_touch": l.MaxHumanTouch,
		"human_touch_used": l.HumanTouchUsed, "min_interval_seconds": l.MinIntervalSec,
		"max_interval_seconds": l.MaxIntervalSec, "version": l.Version,
		"created_at": l.CreatedAt, "updated_at": l.UpdatedAt,
	}
	if l.TaskID != "" {
		v["task_id"] = l.TaskID
	}
	if l.OwnerType != "" {
		v["owner_type"] = l.OwnerType
		v["owner_id"] = l.OwnerID
	}
	if l.TargetKind != "" {
		v["target_kind"] = l.TargetKind
		v["target_id"] = l.TargetID
		v["target_room_id"] = l.TargetRoomID
	}
	if l.SenderType != "" {
		v["sender_type"] = l.SenderType
		v["sender_id"] = l.SenderID
	}
	if l.Prompt != "" {
		v["prompt"] = l.Prompt
	}
	return v
}

func toApprovalView(a *Approval) map[string]any {
	v := map[string]any{
		"approval_id": a.ApprovalID, "subject_type": a.SubjectType, "subject_id": a.SubjectID,
		"action": a.Action, "requested_by": a.RequestedBy, "status": a.Status,
		"comment": a.Comment, "version": a.Version, "created_at": a.CreatedAt,
		"required_role": a.RequiredRole, "quorum": a.Quorum, "approver_type": a.ApproverType,
	}
	if a.Reason != "" {
		v["reason"] = a.Reason
	}
	if a.ApproverUID != "" {
		v["approver_uid"] = a.ApproverUID
	}
	if a.Decision != "" {
		v["decision"] = a.Decision
	}
	if a.ResolvedRole != "" {
		v["resolved_role"] = a.ResolvedRole
	}
	if a.ResolvedVia != "" {
		v["resolved_via"] = a.ResolvedVia
	}
	if a.ResolvedActor != "" {
		v["resolved_actor"] = a.ResolvedActor
	}
	if !a.ExpiresAt.IsZero() {
		v["expires_at"] = a.ExpiresAt
	}
	if !a.DecidedAt.IsZero() {
		v["decided_at"] = a.DecidedAt
	}
	return v
}

func (h *Handler) listLoops(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	var callerTeam, callerID string
	if h.ACL != nil {
		c := CallerFromRequest(r)
		if !c.IsAdmin() {
			callerTeam, callerID = c.TeamUID, c.ActorID
		}
	}
	list, err := h.Store.ListLoops(r.Context(), r.URL.Query().Get("project_uid"), r.URL.Query().Get("team_uid"), r.URL.Query().Get("status"), callerTeam, callerID, limit)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, l := range list {
		out = append(out, toLoopView(l))
	}
	writeJSON(w, http.StatusOK, map[string]any{"loops": out})
}

func (h *Handler) getLoop(w http.ResponseWriter, r *http.Request) {
	l, err := h.Store.GetLoop(r.Context(), r.PathValue("name"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if h.ACL != nil {
		if err := h.authorizeLoop(r.Context(), r, l, false); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, toLoopView(l))
}

// maxUnixSeconds bounds the event window: 9999-12-31T23:59:59Z, the last
// instant MySQL DATETIME can hold. Out-of-domain values must be rejected:
// seekdb in non-strict mode silently degrades them into a full-table match
// while strict engines raise a 1292 error (500).
const maxUnixSeconds = 253402300799

// parseUnixParam parses an optional unix-second window bound. Empty means
// unbounded (0); anything non-numeric, negative or past maxUnixSeconds is a
// client error.
func parseUnixParam(name, raw string) (int64, error) {
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 || v > maxUnixSeconds {
		return 0, invalidRequest("task: " + name + " must be unix seconds within [0, " + strconv.FormatInt(maxUnixSeconds, 10) + "]")
	}
	return v, nil
}

func (h *Handler) listEvents(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	before, err := parseUnixParam("before", r.URL.Query().Get("before"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	after, err := parseUnixParam("after", r.URL.Query().Get("after"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	list, err := h.Store.EventFeed(r.Context(), r.URL.Query().Get("project_uid"), r.URL.Query().Get("task_id"), before, after, limit)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": list})
}

func (h *Handler) listApprovalsHTTP(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := h.Store.ListApprovals(r.Context(), r.URL.Query().Get("subject_type"), r.URL.Query().Get("subject_id"), r.URL.Query().Get("status"), limit)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, a := range list {
		out = append(out, toApprovalView(a))
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvals": out})
}

func (h *Handler) getApprovalHTTP(w http.ResponseWriter, r *http.Request) {
	a, err := h.Store.GetApproval(r.Context(), r.PathValue("id"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toApprovalView(a))
}

// decideApprovalPath serves POST /approvals/{id} where the gateway appends
// the ":decide" suffix to the id (canonical path per 21/26).
func (h *Handler) decideApprovalPath(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(r.PathValue("id"), ":decide")
	h.decideApprovalByID(w, r, id)
}
