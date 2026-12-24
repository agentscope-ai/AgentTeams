package task

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/audit"
)

// Handler serves the task module internal API. The controller gateway
// forwards /internal/v1/tasks* here after authn, claims and audit.
type Handler struct {
	Store *Store
	Log   *slog.Logger
	// ProtocolEnforce enables the upstream review/decision gates
	// (TEAMHARNESS_PROTOCOL_ENFORCE parity; default off).
	ProtocolEnforce bool
	// ACL, when set, enforces the project access matrix on every route
	// (nil keeps the internal/test handler without enforcement).
	ACL *ACLEvaluator
	// registered records every route mounted by RegisterAt, in order;
	// the drift gate reads it via RegisteredRoutes.
	registered []Route
}

// Register mounts the task routes under /api/v1 (the controller-facing
// shape).
func (h *Handler) Register(m *http.ServeMux) { h.RegisterAt(m, "/api/v1") }

// RegisterAt mounts the task routes under prefix (the service internal face
// uses /internal/v1). Every route is also recorded in h.registered so the
// catalog<->mux drift gate can compare the live mux against the static
// Routes table instead of trusting the table alone.
func (h *Handler) RegisterAt(m *http.ServeMux, prefix string) {
	add := func(pattern string, hdl http.HandlerFunc) {
		sp := strings.IndexByte(pattern, ' ')
		h.registered = append(h.registered, Route{Method: pattern[:sp], Pattern: pattern[sp+1:]})
		m.HandleFunc(pattern, h.requestGuard(pattern, hdl))
	}
	// The controller gateway health-checks this path before proxying.
	add("GET "+prefix+"/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	add("POST "+prefix+"/workflows/templates", h.upsertTemplate)
	add("GET "+prefix+"/workflows/templates", h.listTemplates)
	add("GET "+prefix+"/workflows/templates/{tid}/versions/{v}", h.getTemplateVersion)
	add("POST "+prefix+"/workflows/templates/{tid}/publish", h.publishTemplate)
	add("POST "+prefix+"/workflows/{uid}/instantiate", h.instantiateWorkflow)
	add("POST "+prefix+"/workflows/{uid}/upgrade-template", h.upgradeTemplate)
	add("GET "+prefix+"/workflows/{uid}/workstreams", h.listWorkstreams)
	add("GET "+prefix+"/workflows/{uid}/workstreams/{team}", h.getWorkstream)
	// the workstream event timeline. It cannot live under
	// /workflows/{uid}/workstreams/{team}/events: any fourth-segment pattern
	// there has wildcard positions that cross GET
	// /workflows/templates/{tid}/versions/{v} (neither more specific, so
	// ServeMux registration panics). The top-level literal prefix keeps it
	// disjoint from every existing pattern; it is the same resource as the
	// /workflows/{uid}/workstreams/{team} read route, just the event side.
	add("GET "+prefix+"/workstreams/{uid}/{team}/events", h.getWorkstreamEvents)
	add("POST "+prefix+"/workflows/{uid}/approvals", h.decideApproval)
	add("GET "+prefix+"/workflows/{uid}/approvals", h.listApprovals)
	add("POST "+prefix+"/workflows/{uid}/checkpoints", h.createCheckpoint)
	add("GET "+prefix+"/workflows/{uid}/checkpoints", h.listCheckpoints)
	add("GET "+prefix+"/workflows/{uid}", h.getWorkflow)
	add("GET "+prefix+"/workflows/{uid}/events", h.getWorkflowEvents)
	add("POST "+prefix+"/workflows/{uid}/sync", h.syncWorkflow)
	add("POST "+prefix+"/tasks/{id}/approvals", h.requestRestore)
	add("POST "+prefix+"/approvals/{id}/decide", h.decideApprovalHTTP)
	add("POST "+prefix+"/tasks", h.idempotent(h.createTask))
	add("POST "+prefix+"/tasks/{id}/progress", h.progress)
	add("POST "+prefix+"/tasks/{id}/checklist", h.putChecklist)
	add("GET "+prefix+"/tasks/{id}/checklist", h.getChecklist)
	add("POST "+prefix+"/tasks/{id}/reassign", h.idempotent(h.reassign))
	add("POST "+prefix+"/tasks/{id}/renew", h.renewLease)
	add("POST "+prefix+"/tasks/{id}/attention", h.requestAttention)
	add("GET "+prefix+"/tasks/{id}/attention", h.listAttention)
	add("POST "+prefix+"/tasks/{id}/attention/resolve", h.resolveAttention)
	add("POST "+prefix+"/tasks/{id}/reviews", h.reviewTask)
	add("GET "+prefix+"/tasks/{id}/reviews", h.getReview)
	add("PUT "+prefix+"/tasks/{id}/review-gate", h.setReviewGate)
	add("POST "+prefix+"/tasks/{id}/review-gate/start", h.startReviewGate)
	add("POST "+prefix+"/tasks/{id}/review-gate/votes", h.voteReviewGate)
	add("POST "+prefix+"/tasks/{id}/review-gate/decide", h.decideReviewGate)
	add("GET "+prefix+"/tasks/{id}/review-gate", h.getReviewGate)
	add("GET "+prefix+"/projects/{uid}/acl", h.getProjectACL)
	add("GET "+prefix+"/project-org", h.getProjectOrg)
	add("PUT "+prefix+"/project-org", h.putProjectOrg)
	add("PUT "+prefix+"/projects/{uid}/acl", h.putProjectACL)
	add("POST "+prefix+"/projects/{uid}/acl", h.postProjectACL)
	add("PATCH "+prefix+"/projects/{uid}/acl/{principal_type}/{principal_uid}", h.patchProjectACL)
	add("DELETE "+prefix+"/projects/{uid}/acl/{principal_type}/{principal_uid}", h.deleteProjectACL)
	add("POST "+prefix+"/projects/{uid}/acl/transfer-owner", h.postTransferProjectOwner)
	add("POST "+prefix+"/projects/{uid}/acl/leave", h.postLeaveProjectACL)
	add("POST "+prefix+"/projects", h.createProject)
	add("GET "+prefix+"/projects", h.listProjects)
	add("GET "+prefix+"/projects/{uid}", h.getProject)
	// L1: service-side room bindings of one project (uid or key addressed).
	add("GET "+prefix+"/projects/{uid}/rooms", h.getProjectRooms)
	add("GET "+prefix+"/projects/{uid}/nodes", h.listProjectNodes)
	add("POST "+prefix+"/projects/{uid}/nodes", h.createProjectNode)
	add("DELETE "+prefix+"/projects/{uid}/nodes/{nodeId}", h.deleteProjectNode)
	// SPEC-PROJECT-UID-CA v2 (C-side): the write API for the
	// res.project_rooms bindings.
	add("PUT "+prefix+"/projects/{uid}/rooms", h.putProjectRoom)
	// SPEC-PROJECT-UID-CA v2 (C-side): unbind one room from the project.
	add("DELETE "+prefix+"/projects/{uid}/rooms/{roomId}", h.deleteProjectRoom)
	// L1: service-side task event feed of one project (uid or key addressed).
	add("GET "+prefix+"/projects/{uid}/events", h.getProjectEvents)
	// R3 artifact registry: project-scope + task-scope declarations, newest
	// first (read-only; no write/import path yet).
	add("GET "+prefix+"/projects/{uid}/artifacts", h.getProjectArtifacts)
	// C① new feature: project lifecycle history (service-plane snapshots).
	add("GET "+prefix+"/projects/{uid}/history", h.getProjectHistory)
	add("POST "+prefix+"/projects/{uid}/pause", func(w http.ResponseWriter, r *http.Request) { h.projectAction(w, r, "pause") })
	add("POST "+prefix+"/projects/{uid}/resume", func(w http.ResponseWriter, r *http.Request) { h.projectAction(w, r, "resume") })
	add("POST "+prefix+"/projects/{uid}/complete", func(w http.ResponseWriter, r *http.Request) { h.projectAction(w, r, "complete") })
	add("POST "+prefix+"/projects/{uid}/replan", func(w http.ResponseWriter, r *http.Request) { h.projectAction(w, r, "replan") })
	add("POST "+prefix+"/projects/{uid}/cancel", func(w http.ResponseWriter, r *http.Request) { h.projectAction(w, r, "cancel") })
	// generic CAS commit of the project meta document.
	add("PUT "+prefix+"/projects/{uid}/meta", h.putProjectMeta)
	add("POST "+prefix+"/imports/legacy", h.createLegacyImport)
	add("GET "+prefix+"/imports", h.listLegacyImports)
	add("GET "+prefix+"/imports/{id}", h.getLegacyImport)
	add("POST "+prefix+"/imports/{id}/rollback", h.rollbackLegacyImport)
	add("GET "+prefix+"/imports/{id}/conflicts", h.listLegacyImportConflicts)
	add("POST "+prefix+"/loops", h.createLoop)
	add("POST "+prefix+"/loops/{id}/pause", func(w http.ResponseWriter, r *http.Request) { h.loopAction(w, r, "pause") })
	add("POST "+prefix+"/loops/{id}/resume", func(w http.ResponseWriter, r *http.Request) { h.loopAction(w, r, "resume") })
	add("POST "+prefix+"/loops/{id}/trigger", h.triggerLoop)
	add("GET "+prefix+"/loops/{id}/occurrences", h.listLoopOccurrences)
	add("POST "+prefix+"/loops/{id}/occurrences/{oid}/status", h.updateOccurrenceStatus)
	add("GET "+prefix+"/loops/{id}/iterations", h.listLoopIterations)
	add("GET "+prefix+"/occurrences/{id}", h.getOccurrence)
	add("POST "+prefix+"/tasks/{id}/checkpoints", h.createTaskCheckpoint)
	add("GET "+prefix+"/tasks/{id}/checkpoints/{cid}", h.getTaskCheckpoint)
	add("POST "+prefix+"/tasks/{id}/checkpoints/{cid}", h.idempotent(h.restoreTaskCheckpoint))
	add("POST "+prefix+"/tasks/{id}/reopen", h.idempotent(h.reopenTask))
	add("GET "+prefix+"/loops", h.listLoops)
	add("GET "+prefix+"/loops/{name}", h.getLoop)
	add("GET "+prefix+"/events", h.listEvents)
	add("POST "+prefix+"/events", h.publishEvent)
	add("GET "+prefix+"/approvals", h.listApprovalsHTTP)
	add("GET "+prefix+"/approvals/{id}", h.getApprovalHTTP)
	add("POST "+prefix+"/approvals/{id}", h.decideApprovalPath)
	add("GET "+prefix+"/tasks", h.list)
	add("GET "+prefix+"/tasks/{id}", h.get)
	add("GET "+prefix+"/tasks/{id}/timeline", h.timeline)
	add("GET "+prefix+"/tasks/{id}/checkpoints", h.checkpoints)
	add("GET "+prefix+"/tasks/{id}/artifacts", h.artifacts)
	add("POST "+prefix+"/tasks/{id}/artifacts", h.idempotent(h.registerArtifact))
	add("POST "+prefix+"/tasks/{id}/claim", h.claim)
	// generic CAS commit of the task meta document. If-Match is
	// the expected tasks.version (decimal); the endpoint never blind-writes.
	add("PUT "+prefix+"/tasks/{id}/meta", h.putTaskMeta)
	for action := range actionRoutes {
		a := action
		add("POST "+prefix+"/tasks/{id}/"+string(a), h.idempotent(func(w http.ResponseWriter, r *http.Request) {
			h.transition(w, r, a)
		}))
	}
	add("POST "+prefix+"/tasks/{id}/unblock", h.unblock)
}

// RegisteredRoutes returns the routes recorded by RegisterAt in registration
// order.
func (h *Handler) RegisteredRoutes() []Route {
	out := make([]Route, len(h.registered))
	copy(out, h.registered)
	return out
}

var actionRoutes = map[Action]bool{
	ActionPrepare: true, ActionAssign: true, ActionStart: true,
	ActionSubmit: true, ActionAccept: true, ActionReject: true,
	ActionCancel: true, ActionBlock: true, ActionRestore: true,
	// the service-side completion action.
	ActionComplete: true,
}

// workerDeniedTaskCommands are the task commands the 13/21 §4.2 action
// permission table reserves for humans and leaders. A Worker may still
// prepare, claim, submit and block its work; assignment changes, accept,
// reject, complete and cancel are not Worker actions.
var workerDeniedTaskCommands = map[string]bool{
	"assign":   true,
	"reassign": true,
	"accept":   true,
	"reject":   true,
	"complete": true,
	"cancel":   true,
}

// workerTaskCommandAllowed applies the action-role boundary: only a Worker
// is barred from the human/leader commands, and all other actor types keep
// their existing project-ACL authorization.
func workerTaskCommandAllowed(actorType, command string) bool {
	return actorType != "worker" || !workerDeniedTaskCommands[command]
}

// workerTaskCreateAllowed applies 13/21 §4.2's task:create requirement. The
// capability is not represented in the service claims or the project ACL,
// so Worker creation fails closed rather than treating project write as an
// implicit task:create grant.
func workerTaskCreateAllowed(actorType string) bool {
	return actorType != "worker"
}

type taskView struct {
	ID         string `json:"id"`
	ProjectUID string `json:"project_uid"`
	// ProjectKey is the readable owner-scoped key of the task's project
	// (work.projects.project_key), carried alongside the canonical
	// project_uid so view layers can tell key vs uid apart instead of
	// collapsing one into the other. Empty when the task has no project or
	// the project row is unavailable.
	ProjectKey        string          `json:"project_key,omitempty"`
	ParentTaskID      string          `json:"parent_task_id,omitempty"`
	ExecutingTeamID   string          `json:"executing_team_id,omitempty"`
	TaskKind          string          `json:"task_kind"`
	TeamID            string          `json:"team_id,omitempty"`
	MainTaskID        string          `json:"main_task_id,omitempty"`
	ScopeType         string          `json:"scope_type"`
	ScopeID           string          `json:"scope_id,omitempty"`
	ReviewStatus      string          `json:"review_status"`
	ReviewRound       int             `json:"review_round"`
	MaxReviewRounds   int             `json:"max_review_rounds"`
	Reviewers         json.RawMessage `json:"reviewers,omitempty"`
	Title             string          `json:"title"`
	Description       string          `json:"description,omitempty"`
	Status            string          `json:"status"`
	ResultStatus      string          `json:"result_status,omitempty"`
	Priority          int             `json:"priority"`
	AssigneeType      string          `json:"assignee_type,omitempty"`
	AssigneeID        string          `json:"assignee_id,omitempty"`
	CreatorType       string          `json:"creator_type,omitempty"`
	CreatorID         string          `json:"creator_id,omitempty"`
	BlockedReason     string          `json:"blocked_reason,omitempty"`
	SubmissionID      string          `json:"submission_id,omitempty"`
	AcceptanceRef     string          `json:"acceptance_ref,omitempty"`
	CancelReason      string          `json:"cancel_reason,omitempty"`
	ReplacementTaskID string          `json:"replacement_task_id,omitempty"`
	CancelledAt       time.Time       `json:"cancelled_at,omitempty"`
	DecisionStatus    string          `json:"decision_status"`
	LeaseHolderType   string          `json:"lease_holder_type,omitempty"`
	LeaseHolderID     string          `json:"lease_holder_id,omitempty"`
	LeaseUntil        time.Time       `json:"lease_until,omitempty"`
	Attempt           int64           `json:"attempt"`
	Version           int64           `json:"version"`
	CreatedAt         time.Time       `json:"created_at"`
	UpdatedAt         time.Time       `json:"updated_at"`
	// (c)): lineage + origin-family fields (create-path only, (b)).
	RetryOfTaskID      string `json:"retry_of_task_id,omitempty"`
	SourceEventID      string `json:"source_event_id,omitempty"`
	FinalRecipientType string `json:"final_recipient_type,omitempty"`
	FinalRecipientID   string `json:"final_recipient_id,omitempty"`
	DispatchAgentID    string `json:"dispatch_agent_id,omitempty"`
	// the residual metadata document. r1Backend.ReadTask rebuilds
	// the protocol meta.json from the typed fields + metadata_json, so the
	// GET response must carry it (lead coordination 2026-11-21).
	MetadataJSON json.RawMessage `json:"metadata_json,omitempty"`
	// Pause state of the enclosing project, carried on the task view so a
	// task reader (D11 self-related access) can honor the dispatch gates the
	// file-backed lane reads from the project meta: a paused project or a
	// paused loop vetoes dispatch. Project reads stay project-ACL gated
	// (global / standalone projects hide them from team leaders) while the
	// task itself stays readable, so the gate travels with the task. Empty
	// when the task has no project or the project row is unavailable.
	ProjectStatus       string           `json:"project_status,omitempty"`
	ProjectPauseSources []string         `json:"project_pause_sources,omitempty"`
	ProjectPausedLoops  []pausedLoopView `json:"project_paused_loops,omitempty"`
}

// pausedLoopView is the pause signal of one paused loop of the task's project.
type pausedLoopView struct {
	ID           string   `json:"id"`
	Name         string   `json:"name,omitempty"`
	PauseSources []string `json:"pause_sources,omitempty"`
}

// attachProjectPauseState fills the task view's project pause state. It is
// read-only projection for dispatch gates: no task or project ACL decision is
// changed here, and a missing project or loop read leaves the fields empty
// (the caller then keeps its previous behaviour).
func (h *Handler) attachProjectPauseState(ctx context.Context, t *Task, v *taskView) {
	if h == nil || h.Store == nil || t == nil || v == nil || t.ProjectUID == "" {
		return
	}
	p, err := h.Store.GetProject(ctx, t.ProjectUID)
	if err != nil || p == nil {
		return
	}
	v.ProjectKey = p.Key
	v.ProjectStatus = p.Status
	if len(p.PauseSources) > 0 {
		v.ProjectPauseSources = p.PauseSources
	}
	loops, err := h.Store.ListLoops(ctx, t.ProjectUID, "", "paused", "", "", 0)
	if err != nil {
		return
	}
	for _, l := range loops {
		if l == nil {
			continue
		}
		v.ProjectPausedLoops = append(v.ProjectPausedLoops, pausedLoopView{
			ID: l.ID, Name: l.Name, PauseSources: l.PauseSources,
		})
	}
}

func toView(t *Task) taskView {
	v := taskView{
		ID: t.ID, ProjectUID: t.ProjectUID, ParentTaskID: t.ParentTaskID, ExecutingTeamID: t.ExecutingTeamID,
		Title: t.Title, Description: t.Description, Status: string(t.Status), ResultStatus: t.ResultStatus,
		Priority: t.Priority, AssigneeType: t.AssigneeType, AssigneeID: t.AssigneeID,
		CreatorType: t.CreatorType, CreatorID: t.CreatorID, BlockedReason: t.BlockedReason,
		SubmissionID: t.SubmissionID, AcceptanceRef: t.AcceptanceRef, CancelReason: t.CancelReason, ReplacementTaskID: t.ReplacementTaskID, CancelledAt: t.CancelledAt, DecisionStatus: t.DecisionStatus, LeaseHolderType: t.LeaseHolderType,
		LeaseHolderID: t.LeaseHolderID, Attempt: t.Attempt, Version: t.Version,
		CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
		TaskKind: t.TaskKind, TeamID: t.TeamID, MainTaskID: t.MainTaskID, ScopeType: t.ScopeType, ScopeID: t.ScopeID,
		ReviewStatus: t.ReviewStatus, ReviewRound: t.ReviewRound, MaxReviewRounds: t.MaxReviewRounds, Reviewers: t.ReviewersJSON,
		RetryOfTaskID: t.RetryOfTaskID, SourceEventID: t.SourceEventID,
		FinalRecipientType: t.FinalRecipientType, FinalRecipientID: t.FinalRecipientID,
		DispatchAgentID: t.DispatchAgentID, MetadataJSON: t.MetadataJSON,
	}
	if !t.LeaseUntil.IsZero() {
		v.LeaseUntil = t.LeaseUntil
	}
	return v
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeTaskError(w, invalidRequest("offset must be a non-negative integer"))
			return
		}
		offset = n
	}
	// Project refs are uid-or-key across the service surface (the rooms
	// endpoint resolves both); resolve the filter before the ACL check and
	// the query so a project-key filter does not 404 an existing project.
	projectFilter := r.URL.Query().Get("project_uid")
	var filterProject *Project
	if projectFilter != "" {
		p, perr := h.Store.GetProjectByRef(r.Context(), projectFilter, CallerProjectRefScope(CallerFromRequest(r)))
		if perr != nil && !errors.Is(perr, ErrProjectNotFound) {
			writeTaskError(w, perr)
			return
		}
		if perr == nil && p != nil {
			projectFilter = p.UID
			filterProject = p
		}
	}
	caller := CallerFromRequest(r)
	// D11 (TaskForge Worker read range): a Worker's task list is limited to
	// self-related tasks, even with a project/team filter. The design also asks for
	// project summary counts, but fixes no response shape for them; this
	// list narrows the rows only and leaves the summary contract as a
	// tracked design gap rather than inventing field names.
	workerList := caller.ActorType == "worker"
	if workerList && caller.ActorID == "" {
		writeTaskError(w, ErrForbidden)
		return
	}
	filterByTaskACL := false
	if h.ACL != nil {
		projectUID := projectFilter
		teamID := r.URL.Query().Get("team_id")
		if projectUID == "" {
			// A1: a non-admin may list the scope tasks of its own team only;
			// an unfiltered task listing stays admin-only. The sole exception
			// is a delegated external worker: it carries its signed effective
			// team set (Teams) and may list across those teams, with every row
			// still filtered through the project/task ACL.
			if !caller.IsAdmin() {
				if teamID == "" {
					if workerList || !caller.IsExternal() || (caller.TeamUID == "" && len(caller.Teams) == 0) {
						writeTaskError(w, ErrForbidden)
						return
					}
					filterByTaskACL = true
				} else {
					matched := false
					if caller.TeamUID != "" && h.Store.TeamRefsEquivalent(r.Context(), caller.TeamUID, teamID) {
						matched = true
					}
					if !matched {
						for _, team := range caller.Teams {
							if h.Store.TeamRefsEquivalent(r.Context(), team, teamID) {
								matched = true
								break
							}
						}
					}
					if !matched {
						if workerList {
							// D11: a filtered Worker list for a foreign team is
							// hidden like a missing resource.
							writeTaskError(w, ErrACLHidden)
							return
						}
						writeTaskError(w, ErrForbidden)
						return
					}
					// team_id alone is not an ACL: every returned task is still
					// filtered through its project/task ACL after the query.
					filterByTaskACL = true
				}
			}
		} else if filterProject != nil && filterProject.OwnerScope == "global" {
			// Standalone container: tasks follow their own scope fields, so
			// the project row cannot authorize the whole cartesian list.
			if !caller.IsAdmin() {
				filterByTaskACL = true
			}
		} else if err := h.authorizeProject(r.Context(), r, projectUID, false); err != nil {
			// D11 Worker self-read: a Worker may list its self-related tasks
			// in a known project without a project ACL grant. Only the
			// ACL-hidden denial is bypassed; unknown projects and storage
			// errors still fail closed. The query below remains narrowed to
			// self-related rows, so unrelated task titles are never exposed.
			if !(workerList && errors.Is(err, ErrACLHidden)) {
				writeTaskError(w, err)
				return
			}
		}
	}
	rootsOnly := false
	if v := r.URL.Query().Get("roots_only"); v == "1" || v == "true" {
		rootsOnly = true
	}
	query := ListQuery{
		ProjectUID:   projectFilter,
		Status:       State(r.URL.Query().Get("status")),
		AssigneeID:   r.URL.Query().Get("assignee_id"),
		ParentTaskID: r.URL.Query().Get("parent_task_id"),
		TeamID:       r.URL.Query().Get("team_id"),
		RootsOnly:    rootsOnly,
		Limit:        limit,
		Offset:       offset,
	}
	if workerList {
		query.SelfActorID = caller.ActorID
		query.SelfActorType = caller.ActorType
	}
	list, err := h.Store.List(r.Context(), query)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	rawCount := len(list)
	if workerList {
		filtered := make([]*Task, 0, len(list))
		for _, t := range list {
			if taskRelatedToActor(t, caller.ActorType, caller.ActorID) {
				filtered = append(filtered, t)
			}
		}
		list = filtered
	}
	if filterByTaskACL && h.ACL != nil {
		filtered := make([]*Task, 0, len(list))
		for _, t := range list {
			if err := h.ACL.AuthorizeTask(r.Context(), t, caller, false); err == nil {
				filtered = append(filtered, t)
			}
		}
		list = filtered
	}
	out := make([]taskView, 0, len(list))
	for _, t := range list {
		v := toView(t)
		// A project-filtered list already resolved the project row (above);
		// carry its readable key alongside the canonical uid so view layers
		// can map key vs uid without a second lookup.
		if filterProject != nil && filterProject.UID == t.ProjectUID {
			v.ProjectKey = filterProject.Key
		}
		out = append(out, v)
	}
	body := map[string]any{"tasks": out}
	if rawCount == EffectiveListLimit(limit) {
		body["next_offset"] = offset + rawCount
	}
	writeJSON(w, http.StatusOK, body)
}

// taskRelatedToActor reports whether the task is "self-related" for the D11
// Worker list: the principal created it, is its assignee, or currently holds
// its lease. Actor types are matched when the task has one (legacy rows with
// an empty type stay visible) so a human/worker id collision cannot widen the
// list. on_behalf_of is audit-only (D130) and tasks have no such column, so
// it is not part of the relation.
func taskRelatedToActor(t *Task, actorType, actorID string) bool {
	if t == nil || actorID == "" {
		return false
	}
	// Compare Matrix-qualified and bare account names as one identity:
	// main tasks store the assignee as @worker:domain while the signed
	// caller id is the bare worker name.
	actorID = canonicalTaskAccount(actorID)
	same := func(got string) bool {
		return canonicalTaskAccount(got) == actorID
	}
	typeMatches := func(got string) bool {
		if got == "" || got == actorType {
			return true
		}
		// A team Leader is a Worker with leader authority; tasks assigned
		// to the worker identity are the leader's own work.
		switch strings.ToLower(strings.TrimSpace(actorType)) {
		case "leader", "team-leader", "team_leader":
			return strings.ToLower(strings.TrimSpace(got)) == "worker"
		}
		return false
	}
	if (same(t.CreatorID) && typeMatches(t.CreatorType)) ||
		(same(t.AssigneeID) && typeMatches(t.AssigneeType)) ||
		(same(t.LeaseHolderID) && typeMatches(t.LeaseHolderType)) {
		return true
	}
	// The Leader that assigned a plan-dispatched execution task owns its
	// acceptance, so it is related to that task for read access.
	switch strings.ToLower(strings.TrimSpace(actorType)) {
	case "leader", "team-leader", "team_leader":
		return taskAssignedByLeader(t, actorID)
	}
	return false
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), false); err != nil {
		writeTaskError(w, err)
		return
	}
	t, err := h.Store.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	v := toView(t)
	h.attachProjectPauseState(r.Context(), t, &v)
	writeJSON(w, http.StatusOK, v)
}

func (h *Handler) timeline(w http.ResponseWriter, r *http.Request) {
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), false); err != nil {
		writeTaskError(w, err)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := h.Store.Timeline(r.Context(), r.PathValue("id"), limit)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (h *Handler) checkpoints(w http.ResponseWriter, r *http.Request) {
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), false); err != nil {
		writeTaskError(w, err)
		return
	}
	list, err := h.Store.Checkpoints(r.Context(), r.PathValue("id"), 0)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"checkpoints": list})
}

func (h *Handler) artifacts(w http.ResponseWriter, r *http.Request) {
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), false); err != nil {
		writeTaskError(w, err)
		return
	}
	list, err := h.Store.Artifacts(r.Context(), r.PathValue("id"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"artifacts": list})
}

func (h *Handler) claim(w http.ResponseWriter, r *http.Request) {
	var body struct {
		HolderType string `json:"holder_type"`
		HolderID   string `json:"holder_id"`
		TTLSeconds int    `json:"ttl_seconds"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	if body.HolderType == "" {
		body.HolderType = "worker"
	}
	if body.HolderID == "" && CallerFromRequest(r).ActorType != "worker" {
		writeTaskError(w, ErrMissingHolder)
		return
	}
	ttl := time.Duration(body.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = DefaultClaimTTL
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
	body.HolderType, body.HolderID, err = bindWorkerClaimHolder(CallerFromRequest(r), body.HolderType, body.HolderID)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	t, err := h.Store.Claim(r.Context(), r.PathValue("id"), body.HolderType, body.HolderID, ttl, or, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toView(t))
}

func (h *Handler) transition(w http.ResponseWriter, r *http.Request, action Action) {
	var body struct {
		SubmissionID      string          `json:"submission_id"`
		Reason            string          `json:"reason"`
		ApprovalID        string          `json:"approval_id"`
		ResultStatus      string          `json:"result_status"`
		Result            json.RawMessage `json:"result"`
		AcceptanceRef     string          `json:"acceptance_ref"`
		ReplacementTaskID string          `json:"replacement_task_id"`
		// the complete action's final report + artifact refs.
		Report    string   `json:"report"`
		Artifacts []string `json:"artifacts"`
		Unblock   *struct {
			Kind    string `json:"kind"`
			RefID   string `json:"ref_id"`
			ReadyAt string `json:"ready_at"`
		} `json:"unblock"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeBody(r, &body); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	or, err := parseIfMatch(r)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if err := h.authorizeTaskAction(r.Context(), r, r.PathValue("id"), action); err != nil {
		writeTaskError(w, err)
		return
	}
	actor := actorOf(r)
	if !workerTaskCommandAllowed(actor.Type, string(action)) {
		writeTaskError(w, ErrForbidden)
		return
	}
	// Cutover submit path: the controller gateway forwards the caller body
	// verbatim; the canonical submission identity is derived here from the
	// authoritative execution identity so the service transition gate has one.
	if action == ActionSubmit && strings.TrimSpace(body.SubmissionID) == "" {
		if t, gerr := h.Store.Get(r.Context(), r.PathValue("id")); gerr == nil {
			var doc struct {
				Execution struct {
					Generation uint64 `json:"generation"`
					ProcessID  string `json:"process_id"`
					InstanceID string `json:"instance_id"`
				} `json:"execution"`
			}
			_ = json.Unmarshal(t.MetadataJSON, &doc)
			canonical, _ := json.Marshal([]any{t.TeamID, t.ID, doc.Execution.Generation, doc.Execution.ProcessID, doc.Execution.InstanceID, body.ResultStatus, body.Report})
			sum := sha256.Sum256(canonical)
			body.SubmissionID = hex.EncodeToString(sum[:])
		}
	}
	ops := TransitionOpts{ExpectedVersion: or, SubmissionID: body.SubmissionID, Reason: body.Reason, ApprovalID: body.ApprovalID, ResultStatus: body.ResultStatus, ResultJSON: body.Result, AcceptanceRef: body.AcceptanceRef, ReplacementTaskID: body.ReplacementTaskID, ProtocolEnforce: h.ProtocolEnforce, Report: body.Report, Artifacts: body.Artifacts, EnforceWorkerSubmitOwnership: true}
	if body.Unblock != nil {
		ops.UnblockKind, ops.UnblockRef, ops.UnblockAt = body.Unblock.Kind, body.Unblock.RefID, body.Unblock.ReadyAt
	}
	t, err := h.Store.Transition(r.Context(), r.PathValue("id"), action, actor, ops)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toView(t))
}

// ErrMissingHolder marks a claim without a holder id.
var ErrMissingHolder = errors.New("task: claim requires holder_id")

// bindWorkerClaimHolder binds a Worker claim's lease holder to the
// authenticated Worker. A Worker may omit the body holder fields (they are
// derived from the signed claims) but may not claim the lease for another
// holder or holder type; humans and leaders keep the existing caller-supplied
// holder contract.
func bindWorkerClaimHolder(c Caller, holderType, holderID string) (string, string, error) {
	holderType = strings.TrimSpace(holderType)
	if holderType == "" {
		holderType = "worker"
	}
	holderID = strings.TrimSpace(holderID)
	if c.ActorType != "worker" {
		if holderID == "" {
			return "", "", ErrMissingHolder
		}
		return holderType, holderID, nil
	}
	if c.ActorID == "" || holderType != "worker" {
		return "", "", ErrForbidden
	}
	if holderID != "" && holderID != c.ActorID {
		return "", "", ErrForbidden
	}
	return "worker", c.ActorID, nil
}

func parseIfMatch(r *http.Request) (int64, error) {
	v := strings.TrimSpace(r.Header.Get("If-Match"))
	if v == "" {
		return 0, nil
	}
	v = strings.Trim(v, `"`)
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, invalidRequest("task: invalid If-Match")
	}
	return n, nil
}

func actorOf(r *http.Request) Actor {
	return Actor{
		Type: r.Header.Get("X-Atf-Actor-Type"), ID: r.Header.Get("X-Atf-Actor"),
		OnBehalfOfType: r.Header.Get("X-Atf-On-Behalf-Of-Type"), OnBehalfOfID: r.Header.Get("X-Atf-On-Behalf-Of"),
		RequestID: r.Header.Get("X-Request-Id"), TokenJTI: r.Header.Get("X-Atf-Token-Jti"), Client: r.UserAgent(),
		Human: r.Header.Get("X-Atf-Human") == "1",
	}
}

// rejectExternalActor writes the execution-only denial for external worker
// callers on decision/approval/admin surfaces.
func rejectExternalActor(w http.ResponseWriter, r *http.Request) bool {
	if CallerFromRequest(r).IsExternal() {
		writeTaskError(w, ErrForbidden)
		return true
	}
	return false
}

// DefaultBodyLimit is the request-body cap for task routes : a body
// over the limit is rejected with 413 request_too_large.
const DefaultBodyLimit = 1 << 20

// syncWorkflowBodyLimit relaxes the cap for the workflow sync route, whose
// payload carries whole workflow graphs.
const syncWorkflowBodyLimit = 4 << 20

func decodeBody(r *http.Request, dst any) error {
	return decodeBodyLimit(r, dst, DefaultBodyLimit)
}

func decodeBodyLimit(r *http.Request, dst any, limit int64) error {
	// A declared length over the limit fails fast before any read .
	if r.ContentLength > limit {
		return requestTooLarge(limit)
	}
	// MaxBytesReader guards chunked bodies whose length is unknown.
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, limit))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return requestTooLarge(mbe.Limit)
		}
		return invalidRequest("task: invalid request body")
	}
	if int64(len(body)) > limit {
		return requestTooLarge(limit)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return invalidRequest("task: invalid request body")
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return invalidRequest("task: invalid request body")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// Serialize without a trailing newline: ETag-bearing endpoints (project
	// meta , task meta) must return response bytes identical to the
	// canonical document bytes, so the MD5 digest the cutover read path
	// computes from the raw response equals the CAS comparison value the
	// commit path computes from the stored document. json.Encoder.Encode
	// appends one, which is exactly the asymmetry behind the constant-409
	// on workbench project-meta writes (BUG-①).
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = w.Write(b)
}

// ErrInvalidRequest marks a request that failed field-level validation.
var ErrInvalidRequest = errors.New("task: invalid request")

// invalidRequestError wraps a field-validation failure as ErrInvalidRequest
// while keeping the wire message stable for contract consumers.
type invalidRequestError struct{ msg string }

func (e *invalidRequestError) Error() string { return e.msg }
func (e *invalidRequestError) Unwrap() error { return ErrInvalidRequest }

func invalidRequest(msg string) error { return &invalidRequestError{msg: msg} }

// ErrRequestTooLarge marks a request body over the route limit .
// The HTTP layer answers 413 with an RFC 7807 problem+json body carrying
// the limit, instead of a 400 invalid_request.
var ErrRequestTooLarge = errors.New("task: request too large")

type requestTooLargeError struct{ limit int64 }

func (e *requestTooLargeError) Error() string {
	return fmt.Sprintf("task: request body exceeds the %d byte limit", e.limit)
}
func (e *requestTooLargeError) Unwrap() error { return ErrRequestTooLarge }
func (e *requestTooLargeError) Limit() int64  { return e.limit }

func requestTooLarge(limit int64) error { return &requestTooLargeError{limit: limit} }

// writeProblem writes an RFC 7807 problem+json body (: request_too_large
// must carry the limit as a machine-readable field).
func writeProblem(w http.ResponseWriter, status int, code, title, detail string, limit int64) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	p := map[string]any{"status": status, "code": code, "title": title, "detail": detail}
	if limit > 0 {
		p["limit"] = limit
	}
	_ = json.NewEncoder(w).Encode(p)
}

// ErrStateConflict marks an operation whose shape is valid but whose target
// is not in the state the operation requires (reviewing a task that is not
// submitted, restoring a non-blocked checkpoint, rolling back an incomplete
// import batch). The caller must change what it asks for, not retry blindly:
// a conflict, not a server fault.
var ErrStateConflict = errors.New("task: state conflict")

type stateConflictError struct{ msg string }

func (e *stateConflictError) Error() string { return e.msg }
func (e *stateConflictError) Unwrap() error { return ErrStateConflict }

func stateConflict(msg string) error { return &stateConflictError{msg: msg} }

// statusWriter records the response status for the registration-layer audits.
// Task handlers write small JSON bodies only; Unwrap keeps
// http.ResponseController working for future handlers.
type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status, w.wrote = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.status, w.wrote = http.StatusOK, true
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// requestGuard is the single registration/middleware layer of the task
// module. Phase 1 records deny decisions; phase 2 adds the ops-manifest
// audit=true enforcement on the same wrapper. It never changes the response.
func (h *Handler) requestGuard(pattern string, hdl http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		hdl(sw, r)
		if sw.status != http.StatusForbidden || h.Store == nil {
			return
		}
		h.auditDeny(r, pattern)
	}
}

// auditDeny records one authz.deny row for a 403 (best effort: an audit
// failure is logged and never changes the 403 the client sees). The
// subject attribution comes from the matched pattern path values.
func (h *Handler) auditDeny(r *http.Request, pattern string) {
	e := audit.Event{
		RequestID:      r.Header.Get("X-Request-Id"),
		ActorType:      r.Header.Get("X-Atf-Actor-Type"),
		ActorID:        r.Header.Get("X-Atf-Actor"),
		OnBehalfOfType: r.Header.Get("X-Atf-On-Behalf-Of-Type"),
		OnBehalfOfID:   r.Header.Get("X-Atf-On-Behalf-Of"),
		TeamUID:        r.Header.Get("X-Atf-Team"),
		Action:         "authz.deny",
		Decision:       "deny",
		DenyReason:     "403 on " + pattern,
		TokenJTI:       r.Header.Get("X-Atf-Token-Jti"),
		Client:         r.UserAgent(),
	}
	e.ProjectUID, e.TaskID = auditSubject(pattern, r)
	if err := h.Store.RecordAudit(r.Context(), e); err != nil && h.Log != nil {
		h.Log.Warn("deny audit: record", "err", err, "pattern", pattern)
	}
}

// auditSubject derives the project/task columns from the matched route pattern.
func auditSubject(pattern string, r *http.Request) (projectUID, taskID string) {
	if strings.Contains(pattern, "/internal/v1/tasks/") {
		taskID = r.PathValue("id")
	}
	if strings.Contains(pattern, "/internal/v1/projects/") || strings.Contains(pattern, "/internal/v1/workflows/") {
		projectUID = r.PathValue("uid")
	}
	return projectUID, taskID
}

func writeTaskError(w http.ResponseWriter, err error) {
	status, code := http.StatusInternalServerError, "internal"
	hidden := errors.Is(err, ErrACLHidden)
	if errors.Is(err, ErrRequestTooLarge) {
		var tle *requestTooLargeError
		var limit int64
		if errors.As(err, &tle) {
			limit = tle.Limit()
		}
		writeProblem(w, http.StatusRequestEntityTooLarge, "request_too_large", "Request Entity Too Large", err.Error(), limit)
		return
	}
	switch {
	case errors.Is(err, errUnauthenticated):
		status, code = http.StatusUnauthorized, "unauthenticated"
	case errors.Is(err, ErrForbidden):
		status, code = http.StatusForbidden, "forbidden"
	case errors.Is(err, ErrOwnerMustBeHuman):
		status, code = http.StatusBadRequest, "owner_must_be_human"
	case errors.Is(err, ErrInvalidACL):
		status, code = http.StatusBadRequest, "invalid_acl"
	case errors.Is(err, ErrACLPreconditionFailed):
		status, code = http.StatusPreconditionFailed, "acl_precondition_failed"
	case errors.Is(err, ErrPreconditionRequired):
		status, code = http.StatusPreconditionRequired, "precondition_required"
	case errors.Is(err, ErrACLNotAdmin):
		status, code = http.StatusForbidden, "not_project_admin"
	case errors.Is(err, ErrACLCannotManagePeerAdmin):
		status, code = http.StatusForbidden, "cannot_manage_peer_admin"
	case errors.Is(err, ErrACLLastOwner):
		status, code = http.StatusConflict, "last_owner"
	case errors.Is(err, ErrOwnerTransferRequired):
		status, code = http.StatusConflict, "owner_transfer_required"
	case errors.Is(err, ErrTeamRoleForbidden):
		status, code = http.StatusUnprocessableEntity, "team_role_forbidden"
	case errors.Is(err, ErrSelfReview):
		status, code = http.StatusForbidden, "self_review_forbidden"
	case errors.Is(err, ErrReviewMissing):
		status, code = http.StatusConflict, "review_missing"
	case errors.Is(err, ErrReviewNotPassed):
		status, code = http.StatusConflict, "review_not_passed"
	case errors.Is(err, ErrReviewNotConfigured):
		status, code = http.StatusConflict, "review_not_configured"
	case errors.Is(err, ErrReviewSettled):
		status, code = http.StatusConflict, "review_settled"
	case errors.Is(err, ErrApprovalSettled):
		status, code = http.StatusConflict, "approval_settled"
	case errors.Is(err, ErrApprovalDuplicate):
		status, code = http.StatusConflict, "approval_duplicate"
	case errors.Is(err, ErrReviewDuplicate):
		status, code = http.StatusConflict, "review_duplicate_vote"
	case errors.Is(err, ErrReviewEscalated):
		status, code = http.StatusConflict, "review_escalated"
	case errors.Is(err, ErrOccurrenceTransition):
		status, code = http.StatusConflict, "occurrence_transition"
	case errors.Is(err, ErrOccurrenceAnswerOpen):
		status, code = http.StatusConflict, "occurrence_task_open"
	case errors.Is(err, ErrReviewVoter):
		status, code = http.StatusForbidden, "review_voter_required"
	case errors.Is(err, ErrSubmissionIdentityRequired):
		status, code = http.StatusConflict, "submission_identity_required"
	case errors.Is(err, ErrSubmissionIdentityMismatch):
		status, code = http.StatusConflict, "submission_identity_mismatch"
	case errors.Is(err, ErrSubmissionConflict):
		status, code = http.StatusConflict, "submission_conflict"
	case errors.Is(err, ErrResultStatusMismatch):
		status, code = http.StatusConflict, "result_status_mismatch"
	case errors.Is(err, ErrResultDigestMismatch):
		status, code = http.StatusConflict, "result_digest_mismatch"
	case errors.Is(err, ErrUnknownDecisionClass):
		status, code = http.StatusBadRequest, "unknown_decision_class"
	case errors.Is(err, ErrInvalidLeaseTTL):
		status, code = http.StatusBadRequest, "invalid_lease_ttl"
	case errors.Is(err, ErrCancelReasonRequired):
		status, code = http.StatusBadRequest, "cancel_reason_required"
	case errors.Is(err, ErrCancellationConflict):
		status, code = http.StatusConflict, "cancellation_conflict"
	case errors.Is(err, ErrProjectTerminal):
		status, code = http.StatusConflict, "project_terminal"
	case errors.Is(err, ErrProjectTasksNotTerminal):
		status, code = http.StatusConflict, "project_tasks_not_terminal"
	case errors.Is(err, ErrProjectAmbiguous):
		status, code = http.StatusConflict, "ambiguous_project_ref"
	case errors.Is(err, ErrAttentionKindInvalid):
		status, code = http.StatusBadRequest, "attention_kind_invalid"
	case errors.Is(err, ErrAttentionOptionsInvalid):
		status, code = http.StatusBadRequest, "invalid_request"
	case errors.Is(err, ErrAttentionNotFound):
		status, code = http.StatusNotFound, "attention_not_found"
	case errors.Is(err, ErrAttentionResolveRequiresHuman):
		status, code = http.StatusForbidden, "not_a_human_member"
	case errors.Is(err, ErrAttentionNotPending):
		status, code = http.StatusConflict, "attention_not_pending"
	case errors.Is(err, ErrAttentionAlreadyResolved):
		status, code = http.StatusConflict, "attention_already_resolved"
	case errors.Is(err, ErrResolutionNotAnOption):
		status, code = http.StatusBadRequest, "resolution_not_an_option"
	case errors.Is(err, ErrFrozenUnfreezeRequiresApproval), errors.Is(err, ErrTaskFrozen):
		status, code = http.StatusConflict, "frozen_unfreeze_requires_approval"
	case errors.Is(err, ErrApprovalRequiresHuman):
		status, code = http.StatusForbidden, "approval_requires_human"
	case errors.Is(err, ErrIdempotencyConflict):
		status, code = http.StatusConflict, "idempotency_conflict"
	case errors.Is(err, ErrIdempotencyReplayUnavailable):
		status, code = http.StatusConflict, "idempotency_replay_unavailable"
	case errors.Is(err, ErrApprovalRejected), errors.Is(err, ErrApprovalExpired):
		status, code = http.StatusConflict, "approval_rejected"
	case errors.Is(err, ErrDependencyNotSatisfied):
		status, code = http.StatusConflict, "dependency_not_satisfied"
	case errors.Is(err, ErrParentNotFound):
		status, code = http.StatusBadRequest, "parent_not_found"
	case errors.Is(err, ErrParentCycle):
		status, code = http.StatusBadRequest, "parent_cycle"
	case errors.Is(err, ErrCoordinatingParent):
		status, code = http.StatusConflict, "coordinating_parent_not_executable"
	case errors.Is(err, ErrUnfinishedSubtasks):
		status, code = http.StatusConflict, "unfinished_subtasks"
	case errors.Is(err, ErrChecklistIncomplete):
		status, code = http.StatusConflict, "checklist_incomplete"
	case errors.Is(err, ErrChecklistTooManyItems):
		status, code = http.StatusBadRequest, "checklist_too_many_items"
	case errors.Is(err, ErrChecklistItemTooLong):
		status, code = http.StatusBadRequest, "checklist_item_too_long"
	case errors.Is(err, ErrChecklistItemEmpty):
		status, code = http.StatusBadRequest, "checklist_item_empty"
	case errors.Is(err, ErrParentTerminal):
		status, code = http.StatusConflict, "parent_terminal"
	case errors.Is(err, ErrRateLimited):
		status, code = http.StatusTooManyRequests, "rate_limited"
	case errors.Is(err, ErrNotAllowlisted):
		status, code = http.StatusForbidden, "not_allowlisted"
	case errors.Is(err, ErrInvalidEventKind):
		status, code = http.StatusBadRequest, "invalid_event_kind"
	case errors.Is(err, ErrInvalidEventRequest):
		status, code = http.StatusBadRequest, "invalid_request"
	case errors.Is(err, ErrArtifactInvalid):
		status, code = http.StatusUnprocessableEntity, "artifact_invalid"
	case errors.Is(err, ErrConditionNotManual):
		status, code = http.StatusConflict, "condition_not_manual"
	case errors.Is(err, ErrNotBlocked), errors.Is(err, ErrConditionNotMet):
		status, code = http.StatusConflict, "not_unblockable"
	case errors.Is(err, ErrACLHidden):
		w.Header().Set("X-Atf-ACL-Hidden", "1")
		status, code = http.StatusNotFound, "not_found"
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrProjectNotFound), errors.Is(err, ErrLoopNotFound), errors.Is(err, ErrCheckpointNotFound), errors.Is(err, ErrOccurrenceNotFound), errors.Is(err, ErrIterationNotFound), errors.Is(err, ErrConditionNotFound):
		status, code = http.StatusNotFound, "not_found"
	case errors.Is(err, ErrVersionConflict):
		status, code = http.StatusConflict, "conflict_version"
	case errors.Is(err, ErrProgressInvalid):
		status, code = http.StatusBadRequest, "invalid_request"
	case errors.Is(err, ErrTerminalTask):
		status, code = http.StatusConflict, "invalid_transition"
	case errors.Is(err, ErrLeaseHeld):
		status, code = http.StatusConflict, "lease_held"
	case errors.Is(err, ErrLeaseExpired):
		status, code = http.StatusConflict, "lease_expired"
	case errors.Is(err, ErrApprovalRequired):
		status, code = http.StatusConflict, "approval_required"
	case errors.Is(err, ErrStateConflict):
		status, code = http.StatusConflict, "conflict"
	case errors.Is(err, ErrInvalidRequest):
		status, code = http.StatusBadRequest, "invalid_request"
	case errors.Is(err, ErrMissingSubmission), errors.Is(err, ErrMissingReason), errors.Is(err, ErrMissingHolder),
		strings.Contains(err.Error(), "invalid If-Match"), strings.Contains(err.Error(), "invalid request body"),
		strings.Contains(err.Error(), "decision must"), strings.Contains(err.Error(), "kind must"),
		strings.Contains(err.Error(), "node_key is required"),
		strings.Contains(err.Error(), "task: create:"), strings.Contains(err.Error(), "task: project create:"),
		strings.Contains(err.Error(), "project action must"), strings.Contains(err.Error(), "reassign requires"):
		status, code = http.StatusBadRequest, "invalid_request"
	case strings.Contains(err.Error(), "Duplicate entry"):
		status, code = http.StatusConflict, "conflict"
	default:
		var te *TransitionError
		if errors.As(err, &te) {
			status, code = http.StatusConflict, "invalid_transition"
		}
	}
	msg := err.Error()
	if hidden {
		// The public body stays byte-compatible with a missing resource;
		// only the internal header distinguishes the ACL-hidden case.
		msg = "task: not found"
	}
	if status >= 400 {
		slog.Warn("task api error", "status", status, "code", code, "message", msg)
	}
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func (h *Handler) getWorkflow(w http.ResponseWriter, r *http.Request) {
	// Project-instance read requires project ACL reader+ (16 工作流分区).
	// The per-team workstream instances are read through the workstream
	// routes, which enforce the team partition; the project instance is a
	// project-level summary visible to every project reader.
	if h.ACL != nil {
		if err := h.ACL.Authorize(r.Context(), r.PathValue("uid"), CallerFromRequest(r), false); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	view, err := h.Store.GetProjectWorkflow(r.Context(), r.PathValue("uid"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	nodes := make([]map[string]any, 0, len(view.Nodes))
	for _, n := range view.Nodes {
		nodes = append(nodes, map[string]any{"node_key": n.NodeKey, "title": n.Title, "status": n.Status, "task_id": n.TaskID})
	}
	edges := make([]map[string]any, 0, len(view.Edges))
	for _, e := range view.Edges {
		edges = append(edges, map[string]any{"from": e.From, "to": e.To})
	}
	out := map[string]any{
		"instance_id": view.InstanceID, "status": view.Status, "version": view.Version, "nodes": nodes, "edges": edges,
	}
	if view.Values != nil {
		// F1: the project-level fields plus the five-tuple exactly as the
		// file-mode renderer emits it (LangGraph-aligned; the freshness
		// fields stay file-mode only). The controller's read cutover
		// lifts out["wf"] wholesale.
		out["project_id"] = view.ProjectID
		out["title"] = view.Title
		out["project_status"] = view.ProjectStatus
		out["plan_type"] = view.PlanType
		out["team_id"] = view.TeamID
		out["mode"] = view.Mode
		out["pause_reason"] = view.PauseReason
		out["source"] = view.Source
		out["wf"] = map[string]any{
			"nodes":      view.WfNodes,
			"edges":      view.WfEdges,
			"next":       view.Next,
			"interrupts": view.Interrupts,
			"values":     view.Values,
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// getWorkflowEvents serves the workflow event timeline (16 section 6):
// GET /workflows/{uid}/events?cursor=<seq>&limit=<n>&team_uid=<team>. Keyset
// pagination on the instance seq; next_cursor is the last row's seq.
func (h *Handler) getWorkflowEvents(w http.ResponseWriter, r *http.Request) {
	if h.ACL != nil {
		if err := h.ACL.Authorize(r.Context(), r.PathValue("uid"), CallerFromRequest(r), false); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	q := r.URL.Query()
	cursor := int64(0)
	if v := q.Get("cursor"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeTaskError(w, invalidRequest("cursor must be a non-negative integer seq"))
			return
		}
		cursor = n
	}
	limit := defaultWorkflowEventLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeTaskError(w, invalidRequest("limit must be a positive integer"))
			return
		}
		limit = n
	}
	events, err := h.Store.ListWorkflowEvents(r.Context(), r.PathValue("uid"), "", cursor, limit)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := map[string]any{"events": events}
	if len(events) > 0 {
		out["next_cursor"] = events[len(events)-1].Seq
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) syncWorkflow(w http.ResponseWriter, r *http.Request) {
	if h.ACL != nil {
		if err := h.ACL.Authorize(r.Context(), r.PathValue("uid"), CallerFromRequest(r), true); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	var legacy map[string]any
	if err := decodeBodyLimit(r, &legacy, syncWorkflowBodyLimit); err != nil {
		writeTaskError(w, err)
		return
	}
	uid := r.PathValue("uid")
	actor := actorOf(r)
	rep, err := h.Store.ImportProjectWorkflow(r.Context(), uid, legacy, actor)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := map[string]any{
		"instance_id": rep.InstanceID, "instance_created": rep.InstanceCreated,
		"tasks": rep.Tasks, "nodes": rep.Nodes, "edges": rep.Edges, "skipped": rep.Skipped,
	}
	if r.URL.Query().Get("tasks") == "1" {
		trep, err := h.Store.ImportProjectTasks(r.Context(), uid, legacy, actor)
		if err != nil {
			writeTaskError(w, err)
			return
		}
		out["task_import"] = map[string]any{
			"tasks": trep.Tasks, "inserted": trep.Inserted, "existing": trep.Existing,
			"dependencies": trep.Dependencies, "skipped": trep.Skipped, "status_mismatch": trep.StatusMismatch,
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) upsertTemplate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TemplateID      string          `json:"template_id"`
		Key             string          `json:"key"`
		Name            string          `json:"name"`
		Scope           string          `json:"scope"`
		TeamUID         string          `json:"team_uid"`
		ProjectUID      string          `json:"project_uid"`
		OwnerTeamUID    string          `json:"owner_team_uid"`
		OwnerProjectUID string          `json:"owner_project_uid"`
		Definition      json.RawMessage `json:"definition"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	caller := CallerFromRequest(r)
	scope := normalizeTemplateScope(body.Scope)
	if scope == "" {
		writeTaskError(w, invalidRequest("task: workflow template scope must be global, team, or project"))
		return
	}
	ownerTeam := strings.TrimSpace(body.TeamUID)
	if ownerTeam == "" {
		ownerTeam = strings.TrimSpace(body.OwnerTeamUID)
	}
	ownerProject := strings.TrimSpace(body.ProjectUID)
	if ownerProject == "" {
		ownerProject = strings.TrimSpace(body.OwnerProjectUID)
	}
	if scope == "team" && ownerTeam == "" {
		if teams := caller.teamRefs(); len(teams) == 1 {
			ownerTeam = teams[0]
		}
	}
	if scope == "team" && ownerTeam != "" {
		if uid := h.Store.resolveTeamUIDFromRes(r.Context(), ownerTeam); uid != "" {
			ownerTeam = uid
		}
	}
	if scope == "project" && ownerProject == "" {
		ownerProject = caller.ProjectUID
	}
	authorizeScope, authorizeTeam, authorizeProject := scope, ownerTeam, ownerProject
	if !caller.IsAdmin() && body.TemplateID != "" {
		hdr, err := h.Store.GetWorkflowTemplateHeader(r.Context(), body.TemplateID)
		switch {
		case err == nil:
			// An existing template keeps its stored scope and owner; the
			// request body cannot move it to another project or team.
			authorizeScope = normalizeTemplateScope(hdr.Scope)
			authorizeTeam = hdr.OwnerTeamUID
			authorizeProject = hdr.OwnerProjectUID
			scope, ownerTeam, ownerProject = authorizeScope, authorizeTeam, authorizeProject
		case errors.Is(err, ErrNotFound):
			// New template: authorize the requested scope.
		default:
			writeTaskError(w, err)
			return
		}
	}
	if err := h.authorizeTemplateWrite(r.Context(), caller, authorizeScope, authorizeTeam, authorizeProject); err != nil {
		writeTaskError(w, err)
		return
	}
	t, err := h.Store.UpsertWorkflowTemplateScoped(r.Context(), body.TemplateID, body.Key, body.Name, scope, ownerTeam, ownerProject, body.Definition, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"template_id": t.ID, "key": t.Key, "name": t.Name, "scope": t.Scope, "version": t.Version})
}

func (h *Handler) listTemplates(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	caller := CallerFromRequest(r)
	teamUID := strings.TrimSpace(q.Get("team_uid"))
	if teamUID != "" && !h.templateTeamReadable(r.Context(), caller, teamUID) {
		teamUID = ""
	}
	projectUID := strings.TrimSpace(q.Get("project_uid"))
	if projectUID != "" && !h.templateProjectReadable(r.Context(), caller, projectUID) {
		projectUID = ""
	}
	list, err := h.Store.ListWorkflowTemplatesVisible(r.Context(), q.Get("scope"), teamUID, projectUID)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, t := range list {
		out = append(out, map[string]any{"template_id": t.ID, "key": t.Key, "name": t.Name, "scope": t.Scope, "version": t.Version})
	}
	writeJSON(w, http.StatusOK, map[string]any{"templates": out})
}

func (h *Handler) getTemplateVersion(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("tid")
	v := 0
	if s := r.PathValue("v"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			writeTaskError(w, invalidRequest("task: template version must be a non-negative integer"))
			return
		}
		v = n
	}
	caller := CallerFromRequest(r)
	if !caller.IsAdmin() {
		hdr, err := h.Store.GetWorkflowTemplateHeader(r.Context(), tid)
		if err != nil {
			writeTaskError(w, err)
			return
		}
		if err := h.authorizeTemplateRead(r.Context(), caller, hdr.Scope, hdr.OwnerTeamUID, hdr.OwnerProjectUID); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	t, err := h.Store.GetWorkflowTemplate(r.Context(), tid, v)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"template_id": t.ID, "key": t.Key, "name": t.Name, "scope": t.Scope, "version": t.Version, "definition": t.Definition})
}

func (h *Handler) publishTemplate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Version int `json:"version"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	tid := r.PathValue("tid")
	caller := CallerFromRequest(r)
	if !caller.IsAdmin() {
		hdr, err := h.Store.GetWorkflowTemplateHeader(r.Context(), tid)
		if err != nil {
			writeTaskError(w, err)
			return
		}
		if err := h.authorizeTemplateWrite(r.Context(), caller, hdr.Scope, hdr.OwnerTeamUID, hdr.OwnerProjectUID); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	t, err := h.Store.PublishWorkflowTemplate(r.Context(), tid, body.Version, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"template_id": t.ID, "version": t.Version, "status": "published"})
}

func (h *Handler) instantiateWorkflow(w http.ResponseWriter, r *http.Request) {
	if err := h.authorizeProjectAdmin(r.Context(), r.PathValue("uid"), CallerFromRequest(r)); err != nil {
		writeTaskError(w, err)
		return
	}
	var body struct {
		TemplateID string `json:"template_id"`
		Version    int    `json:"version"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	rep, err := h.Store.InstantiateProjectWorkflow(r.Context(), r.PathValue("uid"), body.TemplateID, body.Version, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_uid":      rep.ProjectUID,
		"instance_id":      rep.InstanceID,
		"version":          rep.InstanceVersion,
		"template_id":      rep.TemplateID,
		"template_version": rep.TemplateVersion,
		"definition_hash":  rep.DefinitionHash,
		"nodes":            rep.Nodes,
		"edges":            rep.Edges,
		"changed":          rep.Changed,
	})
}

func (h *Handler) upgradeTemplate(w http.ResponseWriter, r *http.Request) {
	if err := h.authorizeProjectAdmin(r.Context(), r.PathValue("uid"), CallerFromRequest(r)); err != nil {
		writeTaskError(w, err)
		return
	}
	var body struct {
		TemplateID string `json:"template_id"`
		Version    int    `json:"version"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	rep, err := h.Store.UpgradeProjectWorkflowTemplate(r.Context(), r.PathValue("uid"), body.TemplateID, body.Version, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_uid":      rep.ProjectUID,
		"instance_id":      rep.InstanceID,
		"version":          rep.InstanceVersion,
		"template_id":      rep.TemplateID,
		"template_version": rep.TemplateVersion,
		"changed":          rep.Changed,
	})
}

// listWorkstreams lists the project's workstream instances, team-partitioned
// by the caller_team_uid query (16 section 10: the owner team sees all,
// a member team sees only its own).
func (h *Handler) listWorkstreams(w http.ResponseWriter, r *http.Request) {
	caller := CallerFromRequest(r)
	callerTeam := r.URL.Query().Get("caller_team_uid")
	all := false
	if h.ACL != nil {
		if err := h.ACL.Authorize(r.Context(), r.PathValue("uid"), caller, false); err != nil {
			writeTaskError(w, err)
			return
		}
		role, rerr := h.projectRole(r.Context(), r.PathValue("uid"), caller)
		if rerr != nil {
			writeTaskError(w, rerr)
			return
		}
		all = role == "system" || role == "owner" || role == "admin"
		if !all {
			callerTeam = caller.TeamUID
		}
	}
	out, err := h.Store.ListProjectWorkstreams(r.Context(), r.PathValue("uid"), callerTeam, all)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// getWorkstream reads one workstream instance, team-partitioned by the
// caller_team_uid query (16 section 10: cross-team reads are 404).
func (h *Handler) getWorkstream(w http.ResponseWriter, r *http.Request) {
	callerTeam := r.URL.Query().Get("caller_team_uid")
	all := false
	if h.ACL != nil {
		caller := CallerFromRequest(r)
		if err := h.ACL.Authorize(r.Context(), r.PathValue("uid"), caller, false); err != nil {
			writeTaskError(w, err)
			return
		}
		role, rerr := h.projectRole(r.Context(), r.PathValue("uid"), caller)
		if rerr != nil {
			writeTaskError(w, rerr)
			return
		}
		all = role == "system" || role == "owner" || role == "admin"
		if !all && !h.Store.TeamRefsEquivalent(r.Context(), caller.TeamUID, r.PathValue("team")) {
			writeTaskError(w, ErrNotFound)
			return
		}
		callerTeam = caller.TeamUID
		all = true // the handler already applied the team partition above
	}
	v, err := h.Store.GetWorkstreamInstance(r.Context(), r.PathValue("uid"), r.PathValue("team"), callerTeam, all)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// getWorkstreamEvents reads one workstream instance's event timeline, keyset
// paginated like getWorkflowEvents (16 section 6) and team-partitioned like
// getWorkstream (16 section 10: cross-team reads are 404).
func (h *Handler) getWorkstreamEvents(w http.ResponseWriter, r *http.Request) {
	callerTeam := r.URL.Query().Get("caller_team_uid")
	all := false
	if h.ACL != nil {
		caller := CallerFromRequest(r)
		if err := h.ACL.Authorize(r.Context(), r.PathValue("uid"), caller, false); err != nil {
			writeTaskError(w, err)
			return
		}
		role, rerr := h.projectRole(r.Context(), r.PathValue("uid"), caller)
		if rerr != nil {
			writeTaskError(w, rerr)
			return
		}
		all = role == "system" || role == "owner" || role == "admin"
		if !all && !h.Store.TeamRefsEquivalent(r.Context(), caller.TeamUID, r.PathValue("team")) {
			writeTaskError(w, ErrNotFound)
			return
		}
		callerTeam = caller.TeamUID
		all = true
	}
	q := r.URL.Query()
	cursor := int64(0)
	if v := q.Get("cursor"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeTaskError(w, invalidRequest("cursor must be a non-negative integer seq"))
			return
		}
		cursor = n
	}
	limit := defaultWorkflowEventLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeTaskError(w, invalidRequest("limit must be a positive integer"))
			return
		}
		limit = n
	}
	events, err := h.Store.ListWorkstreamEvents(r.Context(), r.PathValue("uid"), r.PathValue("team"), callerTeam, cursor, limit, all)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := map[string]any{"events": events}
	if len(events) > 0 {
		out["next_cursor"] = events[len(events)-1].Seq
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) workflowInstance(w http.ResponseWriter, r *http.Request) (string, bool) {
	view, err := h.Store.GetProjectWorkflow(r.Context(), r.PathValue("uid"))
	if err != nil {
		writeTaskError(w, err)
		return "", false
	}
	return view.InstanceID, true
}

func (h *Handler) decideApproval(w http.ResponseWriter, r *http.Request) {
	if rejectExternalActor(w, r) {
		return
	}
	if h.ACL != nil {
		if err := h.authorizeProjectReview(r.Context(), r.PathValue("uid"), CallerFromRequest(r)); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	var body struct {
		NodeKey  string `json:"node_key"`
		Decision string `json:"decision"`
		Comment  string `json:"comment"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	switch body.Decision {
	case "approved", "rejected", "changes_requested":
	default:
		writeTaskError(w, invalidRequest("task: decision must be approved|rejected|changes_requested"))
		return
	}
	instanceID, ok := h.workflowInstance(w, r)
	if !ok {
		return
	}
	// CallerFromRequest carries ActorID/OnBehalfOfID/TeamUID for the gate
	// ACL evaluation (C5); the store re-derives the reviewer identity.
	a, err := h.Store.DecideWorkflowApproval(r.Context(), r.PathValue("uid"), instanceID, body.NodeKey, CallerFromRequest(r), body.Decision, body.Comment, actorOf(r).RequestID)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approval_id": a.ApprovalID, "node_key": a.NodeKey, "decision": a.Decision, "node_status": a.NodeStatus})
}

func (h *Handler) listApprovals(w http.ResponseWriter, r *http.Request) {
	if h.ACL != nil {
		if err := h.ACL.Authorize(r.Context(), r.PathValue("uid"), CallerFromRequest(r), false); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	instanceID, ok := h.workflowInstance(w, r)
	if !ok {
		return
	}
	list, err := h.Store.ListWorkflowApprovals(r.Context(), instanceID)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, a := range list {
		out = append(out, map[string]any{"approval_id": a.ApprovalID, "node_key": a.NodeKey, "decision": a.Decision, "comment": a.Comment, "decided_at": a.DecidedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvals": out})
}

func (h *Handler) createCheckpoint(w http.ResponseWriter, r *http.Request) {
	if h.ACL != nil {
		if err := h.ACL.Authorize(r.Context(), r.PathValue("uid"), CallerFromRequest(r), true); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	var body struct {
		Kind  string          `json:"kind"`
		Name  string          `json:"name"`
		State json.RawMessage `json:"state"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	instanceID, ok := h.workflowInstance(w, r)
	if !ok {
		return
	}
	cp, err := h.Store.CreateWorkflowCheckpoint(r.Context(), r.PathValue("uid"), instanceID, body.Kind, body.Name, body.State, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"checkpoint_id": cp.CheckpointID, "seq": cp.Seq, "kind": cp.Kind, "state_hash": cp.StateHash})
}

func (h *Handler) listCheckpoints(w http.ResponseWriter, r *http.Request) {
	if h.ACL != nil {
		if err := h.ACL.Authorize(r.Context(), r.PathValue("uid"), CallerFromRequest(r), false); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	instanceID, ok := h.workflowInstance(w, r)
	if !ok {
		return
	}
	list, err := h.Store.ListWorkflowCheckpoints(r.Context(), instanceID)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, cp := range list {
		out = append(out, map[string]any{"checkpoint_id": cp.CheckpointID, "seq": cp.Seq, "kind": cp.Kind, "name": cp.Name, "state_hash": cp.StateHash})
	}
	writeJSON(w, http.StatusOK, map[string]any{"checkpoints": out})
}

func (h *Handler) requestRestore(w http.ResponseWriter, r *http.Request) {
	if rejectExternalActor(w, r) {
		return
	}
	taskID := r.PathValue("id")
	if err := h.authorizeTask(r.Context(), r, taskID, true); err != nil {
		writeTaskError(w, err)
		return
	}
	var body struct {
		Action string `json:"action"`
		Reason string `json:"reason"`
	}
	_ = decodeBody(r, &body)
	a, err := h.Store.RequestApproval(r.Context(), "task", taskID, body.Action, actorOf(r), body.Reason)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toApprovalView(a))
}

func (h *Handler) decideApprovalHTTP(w http.ResponseWriter, r *http.Request) {
	h.decideApprovalByID(w, r, r.PathValue("id"))
}

func (h *Handler) decideApprovalByID(w http.ResponseWriter, r *http.Request, id string) {
	if rejectExternalActor(w, r) {
		return
	}
	if h.ACL != nil {
		a, aerr := h.Store.GetApproval(r.Context(), id)
		if aerr != nil {
			writeTaskError(w, aerr)
			return
		}
		if err := h.approvalVisible(r.Context(), a, CallerFromRequest(r), true); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	var body struct {
		Decision string `json:"decision"`
		Comment  string `json:"comment"`
		Reason   string `json:"reason"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	if body.Comment == "" {
		body.Comment = body.Reason
	}
	version, err := parseIfMatch(r)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	a, err := h.Store.DecideApproval(r.Context(), id, actorOf(r), body.Decision, body.Comment, version)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toApprovalView(a))
}

// unblock serves POST /tasks/{id}/unblock: a human resolves an attention
// condition, then the system-only L1 path moves blocked -> planned.
func (h *Handler) unblock(w http.ResponseWriter, r *http.Request) {
	if rejectExternalActor(w, r) {
		return
	}
	taskID := r.PathValue("id")
	if err := h.authorizeTask(r.Context(), r, taskID, true); err != nil {
		writeTaskError(w, err)
		return
	}
	c, err := h.Store.GetUnblockCondition(r.Context(), taskID)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if c.Kind != "attention" {
		writeTaskError(w, ErrConditionNotManual)
		return
	}
	if !c.SatisfiedAt.IsZero() {
		writeTaskError(w, ErrConditionNotMet)
		return
	}
	if err := h.Store.SatisfyUnblockCondition(r.Context(), taskID); err != nil {
		writeTaskError(w, err)
		return
	}
	t, err := h.Store.UnblockTask(r.Context(), taskID, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (h *Handler) registerArtifact(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if err := h.authorizeTask(r.Context(), r, taskID, true); err != nil {
		writeTaskError(w, err)
		return
	}
	if CallerFromRequest(r).IsExternal() {
		t, gerr := h.Store.Get(r.Context(), taskID)
		if gerr != nil {
			writeTaskError(w, gerr)
			return
		}
		if !externalCanExecuteTask(t, actorOf(r)) {
			writeTaskError(w, ErrForbidden)
			return
		}
	}
	var in ArtifactInput
	if err := decodeBody(r, &in); err != nil {
		writeTaskError(w, err)
		return
	}
	a, err := h.Store.RegisterArtifact(r.Context(), taskID, in, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"artifact_id": a.ArtifactID, "name": a.Name, "object_key": a.ObjectKey,
		"provider": a.Provider, "bucket": a.Bucket, "version_id": a.VersionID,
		"etag": a.ETag, "snapshot_id": a.SnapshotID,
		"size": a.Size, "sha256": a.Sha256, "version": a.Version, "created_at": a.CreatedAt,
	})
}

// reviewTask serves POST /tasks/{id}/reviews (upstream review_task).
func (h *Handler) reviewTask(w http.ResponseWriter, r *http.Request) {
	if rejectExternalActor(w, r) {
		return
	}
	taskID := r.PathValue("id")
	if err := h.authorizeTaskActionRole(r.Context(), r, taskID, "owner", "admin", "reviewer"); err != nil {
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
	rev, err := h.Store.SetReview(r.Context(), taskID, body.Verdict, body.Note, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"review_id": rev.ReviewID, "verdict": rev.Verdict, "reviewer": rev.Reviewer})
}

func (h *Handler) getReview(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if err := h.authorizeTask(r.Context(), r, taskID, false); err != nil {
		writeTaskError(w, err)
		return
	}
	rev, err := h.Store.GetReview(r.Context(), taskID)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if rev == nil {
		writeJSON(w, http.StatusOK, map[string]any{"review": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"review": map[string]any{"review_id": rev.ReviewID, "verdict": rev.Verdict, "reviewer": rev.Reviewer, "note": rev.Note, "created_at": rev.CreatedAt}})
}

func (h *Handler) renewLease(w http.ResponseWriter, r *http.Request) {
	var body struct {
		HolderType string `json:"holder_type"`
		HolderID   string `json:"holder_id"`
		TTLSeconds int    `json:"ttl_seconds"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeBody(r, &body); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	if body.HolderType == "" {
		body.HolderType = "worker"
	}
	if body.HolderID == "" {
		writeTaskError(w, ErrMissingHolder)
		return
	}
	ttl := time.Duration(body.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = DefaultClaimTTL
	}
	if err := h.authorizeTask(r.Context(), r, r.PathValue("id"), true); err != nil {
		writeTaskError(w, err)
		return
	}
	t, err := h.Store.Renew(r.Context(), r.PathValue("id"), body.HolderType, body.HolderID, ttl)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toView(t))
}

// requestAttention serves POST /tasks/{id}/attention (upstream request_attention).
func (h *Handler) requestAttention(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if err := h.authorizeTask(r.Context(), r, taskID, true); err != nil {
		writeTaskError(w, err)
		return
	}
	var req AttentionRequest
	if err := decodeBody(r, &req); err != nil {
		writeTaskError(w, err)
		return
	}
	res, err := h.Store.RequestAttention(r.Context(), taskID, req, actorOf(r), h.ProtocolEnforce)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"attention": attentionView(res.Record),
		"task":      toView(res.Task),
		"reused":    res.Reused,
	})
}

func (h *Handler) listAttention(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if err := h.authorizeTask(r.Context(), r, taskID, false); err != nil {
		writeTaskError(w, err)
		return
	}
	records, err := h.Store.ListAttention(r.Context(), taskID)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(records))
	for _, rec := range records {
		out = append(out, attentionView(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{"attention": out})
}

// resolveAttention serves POST /tasks/{id}/attention/resolve: the structured
// human answer that closes the task's latest pending attention record (the
// service half of the dashboard resolve; the earlier project-scoped
// controller endpoint is retired, so the task-level route is the single
// resolve face). Body: {resolution, comment?, evidence?, kind?, resolved_via?}.
func (h *Handler) resolveAttention(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if err := h.authorizeTask(r.Context(), r, taskID, true); err != nil {
		writeTaskError(w, err)
		return
	}
	var req ResolveAttentionRequest
	if err := decodeBody(r, &req); err != nil {
		writeTaskError(w, err)
		return
	}
	res, err := h.Store.ResolveAttention(r.Context(), taskID, req, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task_id":      taskID,
		"resolved":     true,
		"idempotent":   res.Reused,
		"resolved_via": res.Record.ResolvedVia,
		"resolved_by":  res.Record.ResolvedBy,
		"resolved_at":  res.Record.ResolvedAt,
		"attention":    attentionView(res.Record),
		"task":         toView(res.Task),
	})
}
func attentionView(a *AttentionRecord) map[string]any {
	if a == nil {
		return nil
	}
	v := map[string]any{
		"attention_id": a.AttentionID, "task_id": a.TaskID, "kind": a.Kind,
		"question": a.Question, "attempt": a.Attempt, "resolved": a.Resolved,
		"stall_count": a.StallCount, "created_at": a.CreatedAt, "updated_at": a.UpdatedAt,
	}
	if len(a.Options) > 0 {
		v["options"] = a.Options
	}
	if a.Suggested != "" {
		v["suggested"] = a.Suggested
	}
	if len(a.NMH) > 0 {
		// Optional NMH envelope (contracts/attention.json nmh): returned as
		// stored on the record so the kernel path round-trips it.
		v["nmh"] = json.RawMessage(a.NMH)
	}
	if !a.TimeoutAt.IsZero() {
		v["timeout_at"] = a.TimeoutAt
	}
	if a.Resolved {
		v["resolved_via"], v["resolved_by"], v["resolved_actor"], v["resolved_role"], v["resolved_at"] = a.ResolvedVia, a.ResolvedBy, a.ResolvedActor, a.ResolvedRole, a.ResolvedAt
		if a.Resolution != "" {
			v["resolution"] = a.Resolution
		}
		if a.Comment != "" {
			v["comment"] = a.Comment
		}
		if len(a.EvidenceJSON) > 0 {
			v["evidence"] = json.RawMessage(a.EvidenceJSON)
		}
	}
	return v
}
