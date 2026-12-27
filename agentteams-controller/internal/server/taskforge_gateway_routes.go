package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// mainTaskCancelForRequest reports whether the request names a main task,
// using the meta-cutover reader. It never writes an error response: unknown or
// unavailable tasks stay on the service gateway path.
func mainTaskCancelForRequest(project *ProjectHandler, r *http.Request) bool {
	if project == nil || project.taskForgeReader == nil {
		return false
	}
	body, err := project.taskForgeReader.GetTaskMeta(r.Context(), r.PathValue("id"))
	if err != nil {
		return false
	}
	var meta struct {
		TaskKind string `json:"task_kind"`
	}
	return json.Unmarshal(body, &meta) == nil && meta.TaskKind == "main"
}

func taskForgeClaims(c *authpkg.CallerIdentity, r *http.Request, audience string) taskforge.Claims {
	actorType := taskforge.ActorHuman
	switch c.Role {
	case authpkg.RoleAdmin:
		actorType = taskforge.ActorSystem
	case authpkg.RoleManager:
		actorType = taskforge.ActorManager
	case authpkg.RoleTeamLeader:
		actorType = taskforge.ActorLeader
	case authpkg.RoleWorker:
		actorType = taskforge.ActorWorker
	case authpkg.RoleExternalAgent:
		actorType = taskforge.ActorExternal
	}
	actorID := c.WorkerName
	if actorID == "" {
		actorID = c.Username
	}
	if actorID == "" {
		actorID = c.MatrixUserID
	}
	// L2 humans authenticate via Matrix with the multi-team set from the Human
	// CR (accessibleTeams). The claim carries the set in the existing team
	// field (comma-separated) so the service can evaluate the highest project
	// grant across all memberships; single-team humans keep the same one-team
	// value they had before.
	teamID := c.Team
	if teamID == "" && c.Role == authpkg.RoleHuman && len(c.Teams) > 0 {
		teamID = strings.Join(c.Teams, ",")
	} else if teamID == "" && c.Role == authpkg.RoleExternalAgent && len(c.Teams) == 1 {
		teamID = c.Teams[0]
	}
	projectUID := r.URL.Query().Get("project_uid")
	if projectUID == "" {
		projectUID = r.Header.Get("X-Atf-Project")
	}
	var teams []string
	if c.Role == authpkg.RoleExternalAgent && len(c.Teams) > 0 {
		teams = append([]string(nil), c.Teams...)
	}
	// The signed owner identity is an authorization input only for the
	// assistant (secretary): its project access follows the owner, capped at
	// write by the service. A worker is team-authoritative and never inherits
	// the owner's project access, so only audit attribution carries the
	// registrant (if any).
	ownerHuman := ""
	if c.Role == authpkg.RoleExternalAgent && c.ExternalAgentRole == v1beta1.ExternalAgentRoleAssistant {
		ownerHuman = c.OwnerHuman
	}
	externalAgentRole := ""
	if c.Role == authpkg.RoleExternalAgent {
		externalAgentRole = authpkg.CanonicalExternalAgentRole(c.ExternalAgentRole)
	}
	return taskforge.Claims{
		ActorType: actorType, ActorID: actorID, TeamID: teamID, Teams: teams,
		OnBehalfOf: c.OnBehalfOf, OwnerHuman: ownerHuman,
		ExternalAgentRole: externalAgentRole,
		ProjectUID:        projectUID, Audience: audience,
		RequestID: r.Header.Get("X-Request-Id"), TraceID: r.Header.Get("X-Trace-Id"),
		IssuedAt: time.Now().Unix(),
		// Privileged-human attestation is for L1 humans ONLY (Human CR
		// permissionLevel 1 = admin). The service-side memory actor policy
		// treats `X-Atf-Human: 1` as L1-equivalent (every anchor); an L2
		// (level 2) or L3 (level 3) human carrying the attestation would
		// bypass the own-human/team/project anchor policy entirely.
		// Levels 2/3 flow as ordinary human actors.
		Human: c.HumanPermissionLevel == 1,
	}
}

func withTaskForgeClaims(next http.Handler, audience string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := authpkg.CallerFromContext(r.Context())
		if caller == nil {
			http.Error(w, "invalid or missing bearer token", http.StatusUnauthorized)
			return
		}
		ctx := taskforge.WithClaims(r.Context(), taskForgeClaims(caller, r, audience))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// mfgraphReadProject extracts the project that an MFGraph read request will
// bind to. Explicit query/header context wins, matching taskForgeClaims; the
// projects/{uid}/... path form is used only when neither is present. A
// disagreement between the two is rejected rather than guessing, so the ACL
// gate and the gateway always authorize the same project.
func mfgraphReadProject(r *http.Request) (project string, conflict bool) {
	explicit := strings.TrimSpace(r.URL.Query().Get("project_uid"))
	if explicit == "" {
		explicit = strings.TrimSpace(r.Header.Get("X-Atf-Project"))
	}
	pathProject := ""
	const prefix = "/api/v1/mfgraph/"
	if strings.HasPrefix(r.URL.Path, prefix) {
		rest := strings.TrimPrefix(r.URL.Path, prefix)
		parts := strings.Split(rest, "/")
		if len(parts) >= 2 && parts[0] == "projects" {
			pathProject = strings.TrimSpace(parts[1])
		}
	}
	if pathProject != "" {
		if explicit != "" && explicit != pathProject {
			return "", true
		}
		return pathProject, false
	}
	return explicit, false
}

// guardMFGraphProjectRead enforces the project read ACL before the
// controller forwards an MFGraph read. The service module proxy still applies
// MFGraph's own checks, but it trusts the project claim signed here; the
// caller-supplied project must not become the authorization source.
func guardMFGraphProjectRead(project *ProjectHandler, next http.Handler) http.Handler {
	if project == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := authpkg.CallerFromContext(r.Context())
		if caller == nil {
			next.ServeHTTP(w, r)
			return
		}
		projectID, conflict := mfgraphReadProject(r)
		if conflict {
			httputil.WriteError(w, http.StatusBadRequest, "project_uid does not match the MFGraph project path")
			return
		}
		if projectID == "" {
			next.ServeHTTP(w, r)
			return
		}
		// The path form has no query/header context to feed serviceProjectRead.
		// Give the ACL read the same project context without mutating the
		// caller's request.
		aclReq := r
		if strings.TrimSpace(r.URL.Query().Get("project_uid")) == "" &&
			strings.TrimSpace(r.Header.Get("X-Atf-Project")) == "" {
			aclReq = r.Clone(r.Context())
			aclReq.Header.Set("X-Atf-Project", projectID)
		}
		if !project.authorizeProjectRead(w, aclReq, caller, projectID) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// kernelTaskCreateRoleAllowed is the agent-only role gate for the kernel
// adapter's service-native create lane. Human and external callers must keep
// using the task/v1 protocol create (which verifies Matrix provenance and
// returns a receipt); workers are denied here and by the service create
// contract. Unknown/future roles fail closed.
func kernelTaskCreateRoleAllowed(caller *authpkg.CallerIdentity) bool {
	if caller == nil {
		return false
	}
	switch caller.Role {
	case authpkg.RoleAdmin, authpkg.RoleManager, authpkg.RoleTeamLeader:
		return true
	default:
		return false
	}
}

func requireKernelTaskCreateRole(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !kernelTaskCreateRoleAllowed(authpkg.CallerFromContext(r.Context())) {
			httputil.WriteError(w, http.StatusForbidden, "kernel task create requires a registered Manager, Team Leader or Admin")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// guardExternalAgentAssignment wraps TaskForge assignment surfaces
// (create/assign/reassign/meta commit) so only the owner Human or a Leader
// of one of the owner's teams can assign or instruct an ExternalAgent. An
// external caller is forwarded to the service, which independently enforces
// that it may only execute its own assigned task and can never change the
// assignment. This is the controller-side half of the authority boundary;
// Team CR membership is not consulted (room/team scope is derived from the
// owner Human's live team access).
func guardExternalAgentAssignment(project *ProjectHandler, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if project == nil || r.Body == nil {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			httputil.WriteError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var doc map[string]json.RawMessage
		if len(body) == 0 || json.Unmarshal(body, &doc) != nil {
			next.ServeHTTP(w, r)
			return
		}
		target := assignmentTargetFromMap(doc)
		if target == "" {
			next.ServeHTTP(w, r)
			return
		}
		lookup := project.externalAgentLookup()
		agent, aerr := externalAgentByRef(r.Context(), lookup, target)
		if aerr != nil || agent == nil {
			next.ServeHTTP(w, r)
			return
		}
		caller := authpkg.CallerFromContext(r.Context())
		if caller == nil {
			httputil.WriteError(w, http.StatusUnauthorized, "invalid or missing bearer token")
			return
		}
		if caller.Role == authpkg.RoleExternalAgent {
			// Service-side checks reject assignment changes and foreign-task
			// execution; never treat this controller check as the only gate.
			next.ServeHTTP(w, r)
			return
		}
		if !externalAgentAssignableBy(r.Context(), lookup, caller, caller.Team, agent) {
			httputil.WriteError(w, http.StatusForbidden, "only the owner or a Leader of the owner's team may assign this external agent")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func registerTaskForgeGateway(mux *http.ServeMux, mw *authpkg.Middleware, gw *taskforge.Gateway, ownsTaskList, ownsLegacy, ownsCreate bool, claimsAudience string, project *ProjectHandler) {
	if gw == nil {
		return
	}
	h := withTaskForgeClaims(gw.Handler(), claimsAudience)
	hGuarded := guardExternalAgentAssignment(project, h)
	id := func(r *http.Request) string { return r.PathValue("id") }
	name := func(r *http.Request) string { return r.PathValue("name") }
	reg := func(pattern string, action authpkg.Action, kind string, nameFn authpkg.ResourceNameFunc) {
		mux.Handle(pattern, mw.RequireAuthz(action, kind, nameFn)(h))
	}
	// Transition routes return the canonical TeamHarness receipt envelope: the R1
	// gateway response is the flat service view, while the canonical task tool
	// confirms effects only from the legacy controller receipt shape.
	regReceipt := func(pattern string, action authpkg.Action, nameFn authpkg.ResourceNameFunc, receipt string) {
		mux.Handle(pattern, mw.RequireAuthz(action, "task", nameFn)(canonicalReceiptRoute(h, project, receipt)))
	}
	reg("GET /api/v1/taskforge/tasks", authpkg.ActionList, "task", nil)
	// The kernel adapter's service-native create lane is additive and
	// independent of the legacy route-ownership switches. It never replaces
	// POST /api/v1/tasks: on R1 stacks the protocol CreateTask handler keeps
	// that path (provenance/receipt semantics), while this lane forwards the
	// adapter's agent-authored creates with the caller's claims so the
	// service still enforces project ACL and caller attribution.
	//
	// If the external-agent layer is present, this route must also carry the
	// same external-assignment guard as the legacy create path.
	mux.Handle("POST /api/v1/taskforge/kernel/tasks", mw.Authenticate(requireKernelTaskCreateRole(h)))
	if ownsTaskList {
		reg("GET /api/v1/tasks", authpkg.ActionList, "task", nil)
	}
	// The six legacy-named public task routes change owner only under
	// ROUTES_CUTOVER && gateway; they are not additive TaskForge surfaces.
	if ownsLegacy {
		reg("GET /api/v1/tasks/{id}", authpkg.ActionGet, "task", id)
		regReceipt("POST /api/v1/tasks/{id}/submit", authpkg.ActionUpdate, id, "submit")
		// Completion may reference accepted artifacts that live on the completed
		// execution children; register them on the task before the service
		// validates the completion, then rewrite the references.
		completeHandler := withTaskForgeClaims(completeWithAcceptedArtifacts(gw.Handler(), project, gw), claimsAudience)
		mux.Handle("POST /api/v1/tasks/{id}/complete", mw.RequireAuthz(authpkg.ActionTaskApprove, "task", id)(canonicalReceiptRoute(completeHandler, project, "complete")))
		regReceipt("POST /api/v1/tasks/{id}/accept", authpkg.ActionTaskApprove, id, "accept")
		regReceipt("POST /api/v1/tasks/{id}/reject", authpkg.ActionTaskApprove, id, "reject")
		// Main-task cancellation keeps the controller fence: CancelMainTask
		// writes the task_cancellation receipt and cancels every unfinished
		// execution. Forwarding it to the generic service action would cancel
		// only the main row and leave its child executions running. Other
		// tasks stay on the service action.
		cancel := h
		if project != nil {
			cancel = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mainTaskCancelForRequest(project, r) {
					project.CancelMainTask(w, r)
					return
				}
				h.ServeHTTP(w, r)
			})
		}
		mux.Handle("POST /api/v1/tasks/{id}/cancel", mw.RequireAuthz(authpkg.ActionTaskApprove, "task", id)(cancel))
	}
	reg("POST /api/v1/tasks/{id}/claim", authpkg.ActionUpdate, "task", id)
	reg("POST /api/v1/tasks/{id}/block", authpkg.ActionUpdate, "task", id)
	reg("POST /api/v1/tasks/{id}/unblock", authpkg.ActionTaskApprove, "task", id)
	reg("POST /api/v1/tasks/{id}/approvals", authpkg.ActionTaskApprove, "task", id)
	reg("POST /api/v1/tasks/{id}/checkpoints", authpkg.ActionUpdate, "checkpoint", id)
	reg("GET /api/v1/tasks/{id}/checkpoints/{cid}", authpkg.ActionGet, "checkpoint", id)
	reg("POST /api/v1/tasks/{id}/checkpoints/{cid}", authpkg.ActionUpdate, "checkpoint", id)

	reg("POST /api/v1/tasks/{id}/renew", authpkg.ActionUpdate, "task", id)
	reg("POST /api/v1/tasks/{id}/attention", authpkg.ActionUpdate, "task", id)
	reg("GET /api/v1/tasks/{id}/attention", authpkg.ActionGet, "task", id)
	// Task-scope attention resolve : the human decision surface.
	// The gateway forward (taskforge.Gateway handler) targets the service
	// internal resolve endpoint and preserves the caller claims, so the
	// service-side human-actor requirement is enforced end to end.
	reg("POST /api/v1/tasks/{id}/attention/resolve", authpkg.ActionTaskApprove, "task", id)
	reg("POST /api/v1/tasks/{id}/reviews", authpkg.ActionTaskApprove, "task", id)
	reg("GET /api/v1/tasks/{id}/reviews", authpkg.ActionGet, "task", id)
	// restore is a sensitive action gated by the approvals surface; the
	// controller-side gate therefore maps it to the delete action so only
	// admins can call it directly.
	reg("POST /api/v1/tasks/{id}/restore", authpkg.ActionDelete, "task", id)
	reg("GET /api/v1/tasks/{id}/timeline", authpkg.ActionGet, "task", id)
	reg("GET /api/v1/tasks/{id}/checkpoints", authpkg.ActionGet, "checkpoint", id)
	reg("GET /api/v1/tasks/{id}/artifacts", authpkg.ActionGet, "task", id)
	reg("POST /api/v1/tasks/{id}/progress", authpkg.ActionUpdate, "task", id)
	reg("POST /api/v1/tasks/{id}/artifacts", authpkg.ActionUpdate, "task", id)
	// Loop control plane (R3-1): the whole family is service-native and is
	// owned by the gateway whenever one is configured — independent of
	// TaskForgeRoutesCutover, which only moves the legacy project/task
	// business routes. The service's work.loops row is the authority, so the
	// controller no longer reads or writes Loop CRDs (see loop_routes.go).
	for _, rt := range loopRouteSpecs(name) {
		reg(rt.Pattern, rt.Action, rt.Kind, rt.NameFn)
	}
	reg("GET /api/v1/events", authpkg.ActionList, "task", nil)
	reg("GET /api/v1/approvals", authpkg.ActionList, "task", nil)
	reg("GET /api/v1/approvals/{id}", authpkg.ActionGet, "task", id)
	// Per-human workbench project organization: the route exists whenever the
	// TaskForge gateway is configured, independent of the legacy route
	// cutover flags. The service owns owner derivation, visibility and If-Match.
	reg("GET /api/v1/project-org", authpkg.ActionGet, "project-org", nil)
	reg("PUT /api/v1/project-org", authpkg.ActionUpdate, "project-org", nil)
	// Legacy import is an upgrade/migration tool, not a project business
	// route: it must be reachable in the pre-cutover window (the migration
	// order is import -> room/ACL backfill -> routes cutover). The design
	// contract is global admin only (docs/design/task-contract-extensions.md
	// §5), so the controller gate is stricter than the generic project
	// create permission used by the old cutover-only registration.
	mux.Handle("POST /api/v1/imports/legacy", mw.RequireAuthz(authpkg.ActionCreate, "project", nil)(legacyImportAdminOnly(h)))
	if ownsLegacy {
		reg("GET /api/v1/projects", authpkg.ActionList, "project", nil)
		// Project create must not register a runtime room (DM/team/worker)
		// as the project room. The service owns the create transaction; this
		// controller guard rejects a declared/actual non-project kind before
		// the forward. A missing room.meta is allowed for legacy callers;
		// every new workbench/roomflow room is created with project_room.
		mux.Handle("POST /api/v1/projects", mw.RequireAuthz(authpkg.ActionCreate, "project", nil)(projectCreateRoomGuard(project, h)))
		reg("GET /api/v1/projects/{id}", authpkg.ActionGet, "project", id)
		reg("GET /api/v1/knowledge/scopes", authpkg.ActionList, "knowledge", nil)
		reg("GET /api/v1/knowledge/{scope}/tree", authpkg.ActionGet, "knowledge", nil)
		reg("GET /api/v1/knowledge/{scope}/graph", authpkg.ActionGet, "knowledge", nil)
		reg("GET /api/v1/knowledge/{scope}/content", authpkg.ActionGet, "knowledge", nil)
		reg("GET /api/v1/knowledge/{scope}/search", authpkg.ActionGet, "knowledge", nil)
		reg("POST /api/v1/knowledge/{scope}/reindex", authpkg.ActionUpdate, "knowledge", nil)
		// Memory API (W1): the service memory gateway enforces actor→anchor
		// policy; the controller gate admits the authenticated role and
		// forwards the claims to the service unchanged.
		reg("GET /api/v1/memory/anchors", authpkg.ActionList, "memory", nil)
		reg("GET /api/v1/memory/backend", authpkg.ActionGet, "memory", nil)
		reg("POST /api/v1/memory/anchors/{anchor}/entries", authpkg.ActionCreate, "memory", nil)
		reg("GET /api/v1/memory/anchors/{anchor}/entries", authpkg.ActionList, "memory", nil)
		reg("PUT /api/v1/memory/anchors/{anchor}/entries/{id}", authpkg.ActionUpdate, "memory", nil)
		reg("DELETE /api/v1/memory/anchors/{anchor}/entries/{id}", authpkg.ActionDelete, "memory", nil)
		reg("POST /api/v1/memory/anchors/{anchor}/entries/{id}/restore", authpkg.ActionUpdate, "memory", nil)
		reg("GET /api/v1/memory/anchors/{anchor}/export", authpkg.ActionGet, "memory", nil)
		// 1412 §5.3 contribution + promotion face. Contribute is
		// a create of an immutable PC source; promote is an explicit
		// update act (team fact + memory_promotions row + event).
		reg("POST /api/v1/memory/anchors/{anchor}/contributions", authpkg.ActionCreate, "memory", nil)
		reg("POST /api/v1/memory/anchors/{anchor}/promote", authpkg.ActionUpdate, "memory", nil)
		// 1412 §4.4 outbox cursor: read-only event stream.
		reg("GET /api/v1/memory/events", authpkg.ActionList, "memory", nil)
		// 1412 §4.1 L196 + §4.4 L227 async export job face:
		// POST creates a pending export job (202 + job_id); GET reads the
		// job state (pending|running|done|failed + object_key/sha256).
		reg("POST /api/v1/memory/anchors/{anchor}/export", authpkg.ActionCreate, "memory", nil)
		reg("GET /api/v1/memory/exports/{job_id}", authpkg.ActionGet, "memory", nil)
		// 1412 §4.1 single-entry read + dedicated search face:
		// both read-only; the service enforces actor→anchor policy.
		reg("GET /api/v1/memory/anchors/{anchor}/entries/{id}", authpkg.ActionGet, "memory", nil)
		reg("GET /api/v1/memory/anchors/{anchor}/search", authpkg.ActionList, "memory", nil)
		// 1412 §4.3 Ops face: L1-only deployment/status routes
		// (backend version/capabilities/health + per-anchor last export and
		// stale). The controller gate is the generic memory Get/List; the
		// SERVICE enforces L1-only (non-L1 -> 403 forbidden), same
		// treatment as knowledge reindex.
		reg("GET /api/v1/ops/memory/backends", authpkg.ActionGet, "memory", nil)
		reg("GET /api/v1/ops/memory/anchors/{anchor}", authpkg.ActionGet, "memory", nil)
		reg("POST /api/v1/ops/memory/upgrade-check", authpkg.ActionGet, "memory", nil)
		reg("GET /api/v1/projects/{id}/nodes", authpkg.ActionGet, "project", id)
		// R3 artifact registry read: project-scope + task-scope declarations.
		// The service owns the ACL/hiding contract; the generic project Get
		// gate admits the authenticated caller and the forward carries claims.
		reg("GET /api/v1/projects/{id}/artifacts", authpkg.ActionGet, "project", id)
		reg("POST /api/v1/projects/{id}/nodes", authpkg.ActionUpdate, "project", id)
		reg("DELETE /api/v1/projects/{id}/nodes/{nodeId}", authpkg.ActionUpdate, "project", id)
		reg("GET /api/v1/projects/{id}/acl", authpkg.ActionGet, "project", id)
		reg("PUT /api/v1/projects/{id}/acl", authpkg.ActionUpdate, "project", id)
		reg("POST /api/v1/projects/{id}/acl", authpkg.ActionUpdate, "project", id)
		reg("PATCH /api/v1/projects/{id}/acl/{principal_type}/{principal_uid}", authpkg.ActionUpdate, "project", id)
		reg("DELETE /api/v1/projects/{id}/acl/{principal_type}/{principal_uid}", authpkg.ActionUpdate, "project", id)
		reg("POST /api/v1/projects/{id}/acl/transfer-owner", authpkg.ActionUpdate, "project", id)
		reg("POST /api/v1/projects/{id}/acl/leave", authpkg.ActionUpdate, "project", id)
		reg("POST /api/v1/projects/{id}/pause", authpkg.ActionUpdate, "project", id)
		reg("POST /api/v1/projects/{id}/resume", authpkg.ActionUpdate, "project", id)
		reg("POST /api/v1/projects/{id}/complete", authpkg.ActionUpdate, "project", id)
		reg("POST /api/v1/projects/{id}/replan", authpkg.ActionUpdate, "project", id)
		reg("POST /api/v1/projects/{id}/cancel", authpkg.ActionUpdate, "project", id)
		// project meta commit — completes the write-cutover
		// contract on the gateway side. The generic forward passes
		// If-Match + body through to the service CAS endpoint and echoes
		// the response ETag (workbench putProjectMeta URL semantics
		// unchanged; see project-meta-carrier-trace-20261121.md).
		reg("PUT /api/v1/projects/{id}/meta", authpkg.ActionUpdate, "project", id)
		// (a): task meta commit — completes the task-side write
		// cutover (mirror of the project meta forward above). The legacy
		// PutTaskMeta registration in http.go is skipped under cutover
		// (pattern) so the mux never sees both owners of the route.
		mux.Handle("PUT /api/v1/tasks/{id}/meta", mw.RequireAuthz(authpkg.ActionUpdate, "task", id)(hGuarded))
		// switchover (task/v1 design,): on R1-backend
		// stacks the protocol CreateTask handler (http.go) owns
		// POST /api/v1/tasks and writes through the state backend; the
		// bare service forward below it would assign an opaque id, drop
		// the provenance headers, and panic the mux if registered twice.
		if ownsCreate {
			mux.Handle("POST /api/v1/tasks", mw.RequireAuthz(authpkg.ActionCreate, "task", nil)(hGuarded))
		}
		reg("POST /api/v1/tasks/{id}/prepare", authpkg.ActionUpdate, "task", id)
		mux.Handle("POST /api/v1/tasks/{id}/assign", mw.RequireAuthz(authpkg.ActionUpdate, "task", id)(hGuarded))
		reg("POST /api/v1/tasks/{id}/start", authpkg.ActionUpdate, "task", id)
		mux.Handle("POST /api/v1/tasks/{id}/reassign", mw.RequireAuthz(authpkg.ActionUpdate, "task", id)(hGuarded))
		// workflow/workstream surface (89-op catalog parity). The service
		// enforces the project ACL and team partition end to end; the
		// controller gate stays team-level (no controller-side resource lookup
		// for service-owned uids).
		reg("GET /api/v1/workflows/{id}", authpkg.ActionGet, "project", nil)
		reg("GET /api/v1/workflows/{id}/events", authpkg.ActionGet, "project", nil)
		reg("GET /api/v1/workflows/{id}/workstreams", authpkg.ActionGet, "project", nil)
		reg("GET /api/v1/workflows/{id}/workstreams/{name}", authpkg.ActionGet, "project", nil)
		reg("GET /api/v1/workstreams/{id}/{name}/events", authpkg.ActionGet, "project", nil)
		reg("GET /api/v1/workflows/{id}/approvals", authpkg.ActionGet, "project", nil)
		reg("POST /api/v1/workflows/{id}/approvals", authpkg.ActionUpdate, "project", nil)
		reg("GET /api/v1/workflows/{id}/checkpoints", authpkg.ActionGet, "project", nil)
		reg("POST /api/v1/workflows/{id}/checkpoints", authpkg.ActionUpdate, "project", nil)
		reg("POST /api/v1/workflows/{id}/sync", authpkg.ActionUpdate, "project", nil)
		reg("POST /api/v1/workflows/{id}/instantiate", authpkg.ActionUpdate, "project", nil)
		reg("POST /api/v1/workflows/{id}/upgrade-template", authpkg.ActionUpdate, "project", nil)
		reg("GET /api/v1/workflows/templates", authpkg.ActionList, "project", nil)
		reg("POST /api/v1/workflows/templates", authpkg.ActionUpdate, "project", nil)
		reg("GET /api/v1/workflows/templates/{id}/versions/{name}", authpkg.ActionGet, "project", nil)
		reg("POST /api/v1/workflows/templates/{id}/publish", authpkg.ActionUpdate, "project", nil)

		// loop write surface + occurrences (CreateLoop parity).
		// pause/resume replace the legacy loop control plane (http.go) under
		// cutover: the service loop row is the authoritative store.
		reg("POST /api/v1/loops/{name}/pause", authpkg.ActionUpdate, "loop", name)
		reg("POST /api/v1/loops/{name}/resume", authpkg.ActionUpdate, "loop", name)
		reg("POST /api/v1/loops", authpkg.ActionCreate, "loop", nil)
		reg("POST /api/v1/loops/{name}/trigger", authpkg.ActionUpdate, "loop", name)
		reg("GET /api/v1/loops/{name}/occurrences", authpkg.ActionList, "loop", name)
		reg("POST /api/v1/loops/{name}/occurrences/{oid}/status", authpkg.ActionUpdate, "loop", name)
		reg("GET /api/v1/loops/{name}/iterations", authpkg.ActionList, "loop", name)
		reg("GET /api/v1/occurrences/{oid}", authpkg.ActionGet, "loop", nil)

		// T-59 template versions: list / diff / restore-draft (caller-visible
		// template authorization is enforced service-side).
		reg("GET /api/v1/templates/{id}/versions", authpkg.ActionList, "project", nil)
		reg("GET /api/v1/templates/{id}/versions/{v}/diff", authpkg.ActionGet, "project", nil)
		reg("POST /api/v1/templates/{id}/versions/{v}/restore-draft", authpkg.ActionUpdate, "project", nil)
		// T-56 global artifact registry (caller-visible projects only, service ACL).
		reg("GET /api/v1/artifacts", authpkg.ActionList, "project", nil)
		// The loop control plane is registered above, outside this cutover
		// block: loops are service-native regardless of the task cutover.

		// event publish surface. Legacy import is registered above (pre-cutover)
		// with an admin-only gate; registering it here too would panic the mux.
		reg("POST /api/v1/events", authpkg.ActionUpdate, "task", nil)
		reg("GET /api/v1/imports", authpkg.ActionList, "project", nil)
		reg("GET /api/v1/imports/{id}", authpkg.ActionGet, "project", id)
		reg("POST /api/v1/imports/{id}/rollback", authpkg.ActionDelete, "project", id)
		reg("GET /api/v1/imports/{id}/conflicts", authpkg.ActionGet, "project", id)
		// MFGraph read surface (artifacts). The controller must resolve the
		// caller's project ACL before forwarding: the service module proxy
		// trusts the project claim signed here, so a caller-supplied project
		// must never be the authorization source.
		mfgraphRead := guardMFGraphProjectRead(project, h)
		mux.Handle("GET /api/v1/mfgraph/events", mw.RequireAuthz(authpkg.ActionGet, "project", nil)(mfgraphRead))
		mux.Handle("GET /api/v1/mfgraph/{rest...}", mw.RequireAuthz(authpkg.ActionGet, "project", nil)(mfgraphRead))
		// task checklist + review-gate + reopen (/ parity).
		reg("POST /api/v1/tasks/{id}/checklist", authpkg.ActionUpdate, "task", id)
		reg("GET /api/v1/tasks/{id}/checklist", authpkg.ActionGet, "task", id)
		reg("PUT /api/v1/tasks/{id}/review-gate", authpkg.ActionTaskApprove, "task", id)
		reg("POST /api/v1/tasks/{id}/review-gate/start", authpkg.ActionTaskApprove, "task", id)
		reg("POST /api/v1/tasks/{id}/review-gate/votes", authpkg.ActionTaskApprove, "task", id)
		reg("POST /api/v1/tasks/{id}/review-gate/decide", authpkg.ActionTaskApprove, "task", id)
		reg("GET /api/v1/tasks/{id}/review-gate", authpkg.ActionGet, "task", id)
		reg("POST /api/v1/tasks/{id}/reopen", authpkg.ActionUpdate, "task", id)
	}
	reg("POST /api/v1/approvals/{id}", authpkg.ActionTaskApprove, "task", id)
	reg("GET /api/v1/runner-modules/taskforge/status", authpkg.ActionGet, "runner-module", nil)
	reg("POST /api/v1/runner-modules/taskforge/update", authpkg.ActionUpdate, "runner-module", nil)
	reg("GET /api/v1/config/providers", authpkg.ActionList, "config", nil)
	reg("POST /api/v1/config/providers", authpkg.ActionUpdate, "config", nil)
	reg("GET /api/v1/config/routes", authpkg.ActionList, "config", nil)
	reg("POST /api/v1/config/routes", authpkg.ActionUpdate, "config", nil)
	reg("GET /api/v1/config/grants", authpkg.ActionList, "config", nil)
	reg("POST /api/v1/config/grants", authpkg.ActionUpdate, "config", nil)
	reg("GET /api/v1/config/mcp-servers", authpkg.ActionList, "config", nil)
	reg("POST /api/v1/config/mcp-servers", authpkg.ActionUpdate, "config", nil)
	reg("GET /api/v1/config/module-pins", authpkg.ActionGet, "config", nil)
	reg("GET /api/v1/config/runtime/surfaces", authpkg.ActionList, "config", nil)
	reg("POST /api/v1/config/runtime/surfaces", authpkg.ActionUpdate, "config", nil)
	reg("GET /api/v1/config/runtime/defaults", authpkg.ActionList, "config", nil)
	reg("POST /api/v1/config/runtime/defaults", authpkg.ActionUpdate, "config", nil)
	reg("GET /api/v1/config/policies", authpkg.ActionList, "config", nil)
	reg("POST /api/v1/config/policies", authpkg.ActionUpdate, "config", nil)
	reg("GET /api/v1/config/channels", authpkg.ActionList, "config", nil)
	reg("POST /api/v1/config/channels", authpkg.ActionUpdate, "config", nil)
	reg("GET /api/v1/config/features", authpkg.ActionList, "config", nil)
	reg("POST /api/v1/config/features", authpkg.ActionUpdate, "config", nil)
	// ATHP-MODEL read-only model catalog: global capability metadata plus the
	// embedded template library, served by the service and forwarded verbatim.
	reg("GET /api/v1/model-catalog", authpkg.ActionList, "model-catalog", nil)
	reg("GET /api/v1/operations", authpkg.ActionList, "task", nil)
	reg("GET /api/v1/runner-modules/{name}/modules", authpkg.ActionGet, "runner-module", name)
	reg("POST /api/v1/runner-modules/{name}/rollback", authpkg.ActionUpdate, "runner-module", name)
}

// legacyImportAdminOnly enforces the documented global-admin contract for
// legacy imports. RequireAuthz has already authenticated and set the caller
// context; manager/team/human callers are denied before the gateway forward.
func legacyImportAdminOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := authpkg.CallerFromContext(r.Context())
		if caller == nil || caller.Role != authpkg.RoleAdmin {
			httputil.WriteError(w, http.StatusForbidden, "legacy import requires an admin")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// projectCreateRoomGuard verifies a project-create request's room against the
// Matrix room.meta before the service create transaction. A runtime room
// (team_room/worker_room/direct_room) is never a project room; a missing
// room.meta is allowed for legacy callers (migration/backfill owns those).
func projectCreateRoomGuard(project *ProjectHandler, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			httputil.WriteError(w, http.StatusBadRequest, "invalid project create request")
			return
		}
		var body struct {
			ProjectRoomID string `json:"project_room_id"`
			RoomKind      string `json:"project_room_kind"`
			Standalone    bool   `json:"standalone"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			httputil.WriteError(w, http.StatusBadRequest, "invalid project create request")
			return
		}
		roomID := strings.TrimSpace(body.ProjectRoomID)
		if !body.Standalone && roomID != "" && project != nil && project.matrix != nil {
			if meta, merr := project.matrix.GetRoomState(r.Context(), roomID, "room.meta", "", ""); merr == nil && meta != nil {
				actual := strings.TrimSpace(coordinationString(meta, "roomKind"))
				if actual != "" && actual != "project_room" {
					httputil.WriteError(w, http.StatusConflict, "room.meta roomKind="+actual+" cannot be a project room")
					return
				}
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		next.ServeHTTP(w, r)
	})
}
