package task

import (
	"context"
	"errors"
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
	// A project filter may be a uid, legacy key, or alias; resolve it to the
	// canonical uid so key-addressed loop queries (TeamHarness loopflow) see
	// the loop rows created under the project's ULID. An ambiguous key/alias
	// is a typed 409, never a first-row guess.
	projectRef, perr := h.resolveProjectRef(r.Context(), r, r.URL.Query().Get("project_uid"))
	if perr != nil {
		writeTaskError(w, perr)
		return
	}
	list, err := h.Store.ListLoops(r.Context(), projectRef, r.URL.Query().Get("team_uid"), r.URL.Query().Get("status"), callerTeam, callerID, limit)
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

type eventScope int

const (
	eventScopeAll eventScope = iota
	eventScopeACL
	eventScopeTeamACL
)

// eventCallerScope implements 26-T4a:195 for the global task events feed:
// system/admin pass, manager is route-allowed but still ACL-filtered, L2
// humans and team leaders are scoped to their own team, and workers are
// denied. Every event row is filtered through its task's project/task ACL
// before it is returned; the team scopes add the dispatch-team boundary.
func (h *Handler) eventCallerScope(r *http.Request) (Caller, eventScope, error) {
	c := CallerFromRequest(r)
	switch {
	case c.IsAdmin():
		return c, eventScopeAll, nil
	case c.ActorType == "manager":
		return c, eventScopeACL, nil
	case c.ActorType == "human" || c.ActorType == "team-leader":
		if c.TeamUID == "" {
			return c, eventScopeAll, ErrForbidden
		}
		return c, eventScopeTeamACL, nil
	default:
		return c, eventScopeAll, ErrForbidden
	}
}

func (h *Handler) taskEventsVisible(ctx context.Context, ev FeedEvent, c Caller, scope eventScope) bool {
	if scope == eventScopeAll {
		return true
	}
	t, err := h.Store.Get(ctx, ev.TaskID)
	if err != nil {
		return false
	}
	if scope == eventScopeTeamACL {
		team := t.TeamID
		if team == "" && t.ProjectUID != "" {
			if p, perr := h.Store.GetProject(ctx, t.ProjectUID); perr == nil {
				team = p.OwnerTeamID
			}
		}
		if !h.Store.TeamRefsEquivalent(ctx, c.TeamUID, team) {
			return false
		}
	}
	return h.ACL.AuthorizeTask(ctx, t, c, false) == nil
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
	caller, scope, serr := Caller{}, eventScopeAll, error(nil)
	if h.ACL != nil {
		caller, scope, serr = h.eventCallerScope(r)
		if serr != nil {
			writeTaskError(w, serr)
			return
		}
	}
	projectRef := r.URL.Query().Get("project_uid")
	if projectRef != "" {
		p, perr := h.Store.GetProjectByRef(r.Context(), projectRef, CallerProjectRefScope(CallerFromRequest(r)))
		if perr != nil && !errors.Is(perr, ErrProjectNotFound) {
			writeTaskError(w, perr)
			return
		}
		if perr == nil && p != nil {
			projectRef = p.UID
		}
	}
	list, err := h.Store.EventFeed(r.Context(), projectRef, r.URL.Query().Get("task_id"), before, after, limit)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if h.ACL != nil && scope != eventScopeAll {
		filtered := make([]FeedEvent, 0, len(list))
		for _, ev := range list {
			if h.taskEventsVisible(r.Context(), ev, caller, scope) {
				filtered = append(filtered, ev)
			}
		}
		list = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": list})
}

func (h *Handler) approvalVisible(ctx context.Context, a *Approval, c Caller, write bool) error {
	if h.ACL == nil {
		return nil
	}
	if a.SubjectType != "task" {
		if c.IsAdmin() {
			return nil
		}
		return ErrForbidden
	}
	t, err := h.Store.Get(ctx, a.SubjectID)
	if err != nil {
		return err
	}
	return h.ACL.AuthorizeTask(ctx, t, c, write)
}

func (h *Handler) listApprovalsHTTP(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := h.Store.ListApprovals(r.Context(), r.URL.Query().Get("subject_type"), r.URL.Query().Get("subject_id"), r.URL.Query().Get("status"), limit)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	caller := CallerFromRequest(r)
	for _, a := range list {
		if h.ACL != nil && !caller.IsAdmin() {
			if err := h.approvalVisible(r.Context(), a, caller, false); err != nil {
				continue
			}
		}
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
	if err := h.approvalVisible(r.Context(), a, CallerFromRequest(r), false); err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toApprovalView(a))
}

// decideApprovalPath serves POST /approvals/{id} where the gateway appends
// the ":decide" suffix to the id (canonical path per 21/26).
func (h *Handler) decideApprovalPath(w http.ResponseWriter, r *http.Request) {
	if rejectExternalActor(w, r) {
		return
	}
	id := strings.TrimSuffix(r.PathValue("id"), ":decide")
	h.decideApprovalByID(w, r, id)
}
