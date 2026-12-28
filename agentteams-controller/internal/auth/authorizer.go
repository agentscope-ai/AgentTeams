package auth

import "fmt"

// Action represents an API operation.
type Action string

const (
	ActionCreate         Action = "create"
	ActionUpdate         Action = "update"
	ActionDelete         Action = "delete"
	ActionGet            Action = "get"
	ActionList           Action = "list"
	ActionWake           Action = "wake"
	ActionSleep          Action = "sleep"
	ActionEnsureReady    Action = "ensure-ready"
	ActionReady          Action = "ready"
	ActionWorkerApproval Action = "worker-approval"
	// ActionRuntimeConfig guards the qwenpaw running-config proxy WRITES
	// (PUT /workers/{name}/runtime-config and the /loops/custom mutations).
	// L2 humans may write workers in their own teams (the authorizer
	// allows cross-team so the handler can hide with 404 instead of the
	// authorizer answering 403); team leaders are read-only (denied here,
	// #1216 pattern); workers are denied by default.
	ActionRuntimeConfig Action = "runtime-config"
	// ActionWorkerTools guards the qwenpaw tool-settings WRITE
	// (PATCH /workers/{name}/tools/{tool}: enable / async-execution of
	// built-in tools). L2 humans may write workers in their own teams
	// (the authorizer allows cross-team so the handler can hide with
	// 404 instead of the authorizer answering 403); team leaders are
	// read-only (denied here, #1216 pattern); workers are denied by
	// default.
	ActionWorkerTools         Action = "worker-tools"
	ActionSTS                 Action = "sts"
	ActionStatus              Action = "status"
	ActionRefreshMatrixToken  Action = "refresh-matrix-token"
	ActionGateway             Action = "gateway"
	ActionWorkspaceFilesWrite Action = "workspace-files-write"
	// ActionSkillPublish authorizes POST /api/v1/skills (skill upload,
	// #1221). The handler enforces scope: admin (any scope), platform
	// Manager (deployment), and L2 human (own team).
	ActionSkillPublish       Action = "skill-publish"
	ActionWorkerSkillPreload Action = "worker-skill-preload"
	// ActionTaskApprove guards approval/review decision surfaces. It is kept
	// separate from ActionUpdate so a delegated external assistant, which may
	// create/update its own tasks and report progress/submit, cannot close or
	// vote on approvals — those remain human decisions.
	ActionTaskApprove Action = "task-approve"
)

// AuthzRequest describes the resource being accessed.
type AuthzRequest struct {
	Action       Action
	ResourceKind string // "worker" | "team" | "human" | "manager" | "gateway" | "status" | "credentials" | "project" | "project-meta"
	ResourceName string // target resource name (empty for list operations)
	ResourceTeam string // target resource's team (resolved by handler/middleware)
}

// Authorizer enforces the Role + Team permission matrix.
type Authorizer struct{}

func NewAuthorizer() *Authorizer {
	return &Authorizer{}
}

// Authorize checks whether caller is allowed to perform the requested action.
// Returns nil if allowed, an error describing the denial otherwise.
func isTaskForgeKind(kind string) bool {
	switch kind {
	case "task", "checkpoint", "loop", "runner-module":
		return true
	}
	return false
}

// authorizeTaskForge is the TaskForge role gate. TaskForge remains authoritative for
// task/worker self-boundaries via signed claims; this layer only enforces the
// controller-side role/team boundary.
func (a *Authorizer) authorizeTaskForge(caller *CallerIdentity, req AuthzRequest) error {
	if caller.Role == RoleAdmin {
		return nil
	}
	switch req.ResourceKind {
	case "runner-module":
		return deny(caller, req)
	case "loop":
		// Managers keep the legacy loop-control authority: pause/resume are
		// the legacy loop write routes (POST /loops/{name}/pause|resume), and
		// the handler still enforces the admin-only release of the user pause
		// source. Read/list stay available to managers for the gateway loop
		// read surface; other loop writes remain admin-only.
		if caller.Role == RoleManager && (req.Action == ActionGet || req.Action == ActionList || req.Action == ActionUpdate) {
			return nil
		}
		return deny(caller, req)
	case "task":
		switch caller.Role {
		case RoleManager:
			if req.Action == ActionGet || req.Action == ActionList {
				return nil
			}
		case RoleHuman, RoleTeamLeader:
			switch req.Action {
			case ActionGet, ActionList, ActionCreate, ActionUpdate, ActionTaskApprove:
				return a.requireSameTeam(caller, req)
			}
		case RoleWorker:
			if req.Action == ActionGet || req.Action == ActionList || req.Action == ActionUpdate || req.Action == ActionTaskApprove {
				return a.requireSameTeam(caller, req)
			}
		case RoleExternalAgent:
			// Both external roles (owner-bound assistant and team-owned
			// worker) share this execution matrix: read their effective team
			// task scope, create tasks and report progress/submit via the same
			// Team/Task protocol. Neither can approve/review
			// (ActionTaskApprove), delete (restore), or touch checkpoints
			// beyond read. The role-specific scope is in caller.Teams.
			switch req.Action {
			case ActionGet, ActionList, ActionCreate, ActionUpdate:
				return a.requireSameTeam(caller, req)
			}
		}
		return deny(caller, req)
	case "checkpoint":
		switch caller.Role {
		case RoleManager:
			if req.Action == ActionGet || req.Action == ActionList {
				return nil
			}
		case RoleHuman, RoleTeamLeader:
			// Manual checkpoint create/restore is an H/L action. The
			// controller only knows the caller role and team, not the
			// project ACL, so it must not reject legitimate human project
			// roles (owner/admin/reviewer/contributor) before the service
			// evaluates the task's project ACL. Non-members are hidden by
			// the service's ACL-hidden response.
			switch req.Action {
			case ActionGet, ActionList, ActionCreate, ActionUpdate:
				return a.requireSameTeam(caller, req)
			}
		case RoleWorker:
			if req.Action == ActionGet {
				return a.requireSameTeam(caller, req)
			}
		}
		return deny(caller, req)
	}
	return deny(caller, req)
}

func (a *Authorizer) Authorize(caller *CallerIdentity, req AuthzRequest) error {
	if caller == nil {
		return fmt.Errorf("authorization denied: no caller identity")
	}

	if isTaskForgeKind(req.ResourceKind) {
		return a.authorizeTaskForge(caller, req)
	}
	if req.ResourceKind == "project-org" {
		return a.authorizeProjectOrg(caller, req)
	}

	switch caller.Role {
	case RoleAdmin, RoleManager:
		return nil // full access

	case RoleTeamLeader:
		// Team leaders read their own team's skill catalog (the assign
		// surface) but never publish: uploads are admin (any scope) and
		// L2 human (own team) only (#1221).
		return a.authorizeTeamLeader(caller, req)

	case RoleHuman:
		return a.authorizeHuman(caller, req)

	case RoleWorker:
		return a.authorizeWorker(caller, req)

	case RoleExternalAgent:
		return a.authorizeExternalAgent(caller, req)

	default:
		return fmt.Errorf("authorization denied: unknown role %q", caller.Role)
	}
}

// authorizeExternalAgent is the explicit least-privilege matrix shared by both
// external roles (owner-bound assistant and team-owned worker). The roles
// differ in how caller.Teams is resolved and who may assign them
// (authenticator / externalAgentAssignableBy / TeamReconciler); their hard
// limits are identical. An external agent may READ the teams/projects/tasks in
// its effective scope (handlers filter each list/get by caller.Teams, exactly
// like L2 humans) and use TaskForge's execution actions (handled in
// authorizeTaskForge). Everything else — owner/admin actions, member and
// credential management, approvals, team admin, and every other team — is
// denied by default.
func (a *Authorizer) authorizeExternalAgent(caller *CallerIdentity, req AuthzRequest) error {
	switch req.ResourceKind {
	case "status":
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}

	case "team":
		// Handler filters GetTeam/ListTeams by caller.Teams; no team writes.
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}

	case "worker":
		// Read-only team roster visibility; handlers hide out-of-scope
		// workers as 404 and scrub MCP endpoint credentials.
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}

	case "project":
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}

	case "project-meta":
		if req.Action == ActionGet {
			return nil
		}

	case "task-meta":
		// Legacy task read/execute path. The external worker identity may
		// update task meta for assigned executions (begin/progress/submit
		// under a non-cutover deployment); the handlers enforce the exact
		// assignee identity and deny decision/approval lanes. Team scope is
		// enforced here and again in the handler's task -> team resolution.
		if req.Action == ActionGet || req.Action == ActionUpdate {
			return a.requireSameTeam(caller, req)
		}

	case "mcp-server":
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}

	case "skills":
		// Read the team skill catalog only; publishing is denied.
		if req.Action == ActionList {
			return nil
		}

	case "coding-runs":
		// Read-only transcript visibility, handler hides out-of-scope runs.
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}

	case "knowledge", "memory":
		// Owner-bound external assistants follow the owner's anchors read-only
		// (Phase 1). The service enforces the anchor/scope policy and rejects
		// every write for external actors; the owner's team scope travels in
		// the signed claims.
		if caller.Role == RoleExternalAgent &&
			caller.ExternalAgentRole == "assistant" &&
			caller.OwnerHuman != "" &&
			(req.Action == ActionGet || req.Action == ActionList) {
			return nil
		}
	}
	return deny(caller, req)
}

// authorizeProjectOrg is the controller gate for the per-human workbench
// project organization document (GET/PUT /api/v1/project-org). Only an admin
// (including an L1 human admin, who authenticates as RoleAdmin) and an L2
// human may read or replace it. Managers, team leaders, workers, external
// agents and the worker-scoped read-only L3 human are denied here; the
// service independently derives the owner from the signed claims and refuses
// non-human actors again.
func (a *Authorizer) authorizeProjectOrg(caller *CallerIdentity, req AuthzRequest) error {
	if req.Action != ActionGet && req.Action != ActionUpdate {
		return deny(caller, req)
	}
	switch caller.Role {
	case RoleAdmin:
		return nil
	case RoleHuman:
		if len(caller.AccessibleWorkers) > 0 || caller.HumanPermissionLevel == 3 {
			return deny(caller, req)
		}
		return nil
	default:
		return deny(caller, req)
	}
}

// authorizeHuman is the permission matrix for L2 humans (Human CR
// permissionLevel=2, authenticated by Matrix token). Humans view the teams
// and workers in their accessibleTeams scope; they must NOT manage workers or
// refresh credentials. Since W-PR-2 they may update (pause/resume/replan/
// lifecycle) projects within their accessibleTeams scope, enforced
// code-level by requireSameTeam — a cross-team write is denied even if the
// model ignores any prompt-level guidance. The handler filters list results
// by caller.Teams (accessibleTeams).
func (a *Authorizer) authorizeHuman(caller *CallerIdentity, req AuthzRequest) error {
	switch req.ResourceKind {
	case "status":
		return nil // read-only cluster info

	case "memory":
		// Memory content authorization is the service Actor policy
		// (own human + claimed team/project; never another human/agent).
		// The controller admits the authenticated role; it must not hide
		// anchors by resolving actor claims itself.
		switch req.Action {
		case ActionGet, ActionList, ActionCreate, ActionUpdate, ActionDelete:
			return nil
		}
		return deny(caller, req)

	case "project":
		switch req.Action {
		case ActionList, ActionGet:
			return nil // handler filters by accessibleTeams
		case ActionCreate:
			// W-PR-2: L2 humans may create projects within their accessible
			// teams. The handler resolves the requested team_id and calls
			// checkProjectAccess (the middleware cannot resolve project ->
			// team, so requireSameTeam short-circuits on an empty
			// ResourceTeam; the handler-side check is the real boundary).
			return a.requireSameTeam(caller, req)
		case ActionUpdate:
			// W-PR-2: L2 humans may write (pause/resume/replan/lifecycle)
			// projects within their accessibleTeams scope. requireSameTeam
			// rejects cross-team writes at the code level (the model cannot
			// bypass it), matching the upstream MCP code-level role checks.
			return a.requireSameTeam(caller, req)
		default:
			return deny(caller, req)
		}

	case "project-read":
		// Legacy project-scoped read routes: the handler asks the service
		// project ACL with the caller's real claims. This layer only carries
		// the read action; project writes stay on the "project" matrix above.
		if req.Action == ActionGet {
			return nil
		}
		return deny(caller, req)

	case "project-meta", "task-meta":
		// Conditional commit endpoints (#1402 project, #1471 task): same
		// criteria as the "project" Update — L2 humans commit meta only
		// within their accessibleTeams scope. The middleware cannot resolve
		// project/task -> team (empty ResourceTeam short-circuits
		// requireSameTeam); the handler is the real team boundary.
		if req.Action == ActionGet {
			return nil // record handlers filter scoped reads, as for project Get
		}
		if req.Action == ActionUpdate {
			return a.requireSameTeam(caller, req)
		}
		return deny(caller, req)

	case "team":
		if req.Action == ActionGet || req.Action == ActionList {
			return nil // handler filters by accessibleTeams
		}
		if req.Action == ActionCreate && caller.CanCreateTeams {
			return nil // quota is enforced in the create handler
		}
		return deny(caller, req)

	case "mcp-server":
		// Deployment MCP catalog (GET /api/v1/mcp-servers): L2 humans read
		// the catalog scoped to their accessibleTeams. Like the worker
		// list, the authorizer does not reject cross-team access — the
		// handler filters by caller.Teams (accessibleTeams), hiding
		// out-of-scope entries rather than probing via 403.
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}
		return deny(caller, req)

	case "worker":
		if req.Action == ActionGet || req.Action == ActionList {
			return nil // handler filters by accessibleTeams
		}
		if req.Action == ActionCreate && caller.CanCreateWorkers {
			return nil // quota is enforced in the create handler
		}
		// L2 humans may update workers within their accessibleTeams scope
		// (self-service skill / MCP configuration). The middleware cannot
		// resolve worker -> team, so requireSameTeam short-circuits on an
		// empty ResourceTeam; the UpdateWorker handler enforces the real
		// boundary (team scope + field whitelist), matching the W-PR-2
		// project-write pattern.
		if req.Action == ActionUpdate {
			return a.requireSameTeam(caller, req)
		}
		if req.Action == ActionWorkspaceFilesWrite {
			// W3②-rw: L2 humans may write knowledge base files of workers
			// in their own teams. Like ActionGet/ActionList this action is
			// NOT rejected cross-team at the authorizer level: the
			// middleware resolves the worker's team, and a 403 here would
			// let a scoped caller probe which workers exist in other teams
			// (anti-probing). The handler is the real boundary — it
			// hides cross-team workers as 404 and enforces the per-user
			// workspaceFileAccess flag and the knowledge base allowlist.
			return nil
		}
		if req.Action == ActionWorkerApproval {
			// L2 humans may change the tool-approval level of workers in
			// their own teams. Like ActionGet this action is NOT rejected
			// cross-team at the authorizer level: a 403 here would let a
			// scoped caller probe which workers exist in other teams
			// (anti-probing). All real enforcement happens in the
			// HANDLER, not in this authorizer/middleware:
			// ApprovalHandler.approvalScope performs the worker→team
			// resolution, hides cross-team and standalone workers as
			// 404, and denies team leaders (read-only). The authorizer
			// deliberately allows so the handler can hide with 404
			// instead of the authorizer answering 403.
			return nil
		}
		if req.Action == ActionRuntimeConfig {
			// L2 humans may write the running-config of workers in their
			// own teams (the workbench 5-tab). Same reasoning as
			// ActionWorkerApproval: allowed here, hidden as 404 by the
			// handler when cross-team.
			return nil
		}
		if req.Action == ActionWorkerTools {
			// L2 humans may toggle the built-in tools of workers in their
			// own teams (enable / async-execution). Same reasoning as
			// ActionWorkerApproval: allowed here, hidden as 404 by the
			// handler when cross-team.
			return nil
		}
		if req.Action == ActionWorkerSkillPreload {
			// Per-worker skill preload policy (QwenPaw 2.2.1): L2 humans
			// may toggle preload on workers in their own teams. Like
			// ActionGet this action is NOT rejected cross-team at the
			// authorizer level: a 403 here would let a scoped caller probe
			// which workers exist in other teams (anti-probing). All
			// real enforcement happens in the HANDLER: WorkerSkillsHandler
			// performs the worker→team resolution and hides cross-team and
			// standalone workers as 404. Team leaders and worker-role
			// callers are denied at the authorizer level (default) and
			// never reach the handler — team leaders stay read-only on
			// skill runtime policy.
			return nil
		}
		return deny(caller, req)

	case "skills":
		// Skill catalog (list) + team-skill upload (#1221); the team-scope
		// boundary is enforced in the handler (404 anti-probing, same as
		// for L2 humans).
		if req.Action == ActionList || req.Action == ActionSkillPublish {
			return nil
		}
		return deny(caller, req)

	case "audit":
		// L2 humans may read audit events of their own teams (#1245).
		// The middleware cannot resolve the requested team scope, so the
		// handler is the real boundary: ?team= is mandatory for scoped
		// callers, cross-team reads are hidden as 404 (anti-probing),
		// and unscoped reads are L1 only.
		if req.Action == ActionGet {
			return nil
		}
		return deny(caller, req)

	case "coding-runs":
		// Coding-run transcript visibility (read-only, 路 A): L2 humans
		// read the coding-run transcripts of teams in their accessibleTeams.
		// Not rejected cross-team at the authorizer (a 403 would let a scoped
		// caller probe which tasks exist); the handler (visibleTaskPrefixes +
		// 404) is the real boundary, hiding out-of-scope runs as 404.
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}
		return deny(caller, req)

	case "knowledge":
		// Unified knowledge scopes (GET /api/v1/knowledge/*): the service
		// knowledge module owns the scope ACL and answers out-of-scope reads
		// as 404 (it filters L2/L3 human scopes). The controller must not
		// pre-deny these reads or L2 callers never reach that check. Reindex
		// (ActionUpdate) is maintenance and stays L1 (Admin/Manager only, who
		// bypass this switch), so every other role is denied here.
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}
		return deny(caller, req)

	case "model-catalog":
		// The platform model catalog is a read-only, global capability
		// directory; the service answers only registered catalog/template
		// data (no per-caller model data). Every authenticated role may read
		// it; writes remain L1 (admin/manager bypass this switch).
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}
		return deny(caller, req)

	default:
		return deny(caller, req)
	}
}

func (a *Authorizer) authorizeTeamLeader(caller *CallerIdentity, req AuthzRequest) error {
	switch req.ResourceKind {
	case "status":
		return nil // read-only cluster info

	case "memory":
		// Memory content authorization is the service Actor policy; the
		// controller admits the authenticated role and forwards its claims.
		switch req.Action {
		case ActionGet, ActionList, ActionCreate, ActionUpdate, ActionDelete:
			return nil
		}
		return deny(caller, req)

	case "worker":
		return a.authorizeTeamLeaderWorkerAction(caller, req)

	case "team":
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}
		return deny(caller, req)

	case "human":
		// Team leaders may only list the Human registry, and only so the
		// handler can scope rows to the humans who can open a Leader DM:
		// L1 humans, humans whose accessibleTeams covers the leader's own
		// Team, and the Team's admin/humanMembers. Single-Human reads and
		// every write stay admin/manager only.
		if req.Action == ActionList {
			return nil
		}
		return deny(caller, req)

	case "mcp-server":
		// Deployment MCP catalog: team leaders read the catalog scoped to
		// their own team (the handler filters by caller team).
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}
		return deny(caller, req)

	case "credentials":
		// Credential endpoints (STS + Matrix token refresh) are always
		// self-scoped: the issued token / refreshed credential is bound to the
		// calling identity, and these routes never embed a target ResourceName
		// (the handler uses caller.Username), so no requireSelf check is needed.
		if req.Action == ActionSTS || req.Action == ActionRefreshMatrixToken {
			return nil
		}
		return deny(caller, req)

	case "skills":
		// Skill catalog read-only: leaders read their own team's catalog as
		// the assign surface. Publishing is admin (any scope) and L2 human
		// (own team) only — leader upload is denied here (the handler
		// re-checks; both layers are pinned by tests).
		if req.Action == ActionList {
			return nil
		}
		return deny(caller, req)

	case "project":
		// Projects live under teams/{team}/shared/projects/ (team-scoped) or the
		// global shared/projects/ prefix. Team leaders may list projects, read
		// workflow detail, and (W-PR-2) create/pause/resume/replan projects for
		// their own team only.
		switch req.Action {
		case ActionList:
			return nil // handler filters by team prefix
		case ActionGet, ActionUpdate, ActionCreate:
			return a.requireSameTeam(caller, req)
		default:
			return deny(caller, req)
		}

	case "project-read":
		// Legacy project-scoped read routes: the handler's service project ACL
		// gate is authoritative. Keep the controller-side role/team boundary
		// (a team-less leader cannot pass requireSameTeam).
		if req.Action == ActionGet {
			return a.requireSameTeam(caller, req)
		}
		return deny(caller, req)

	case "project-meta", "task-meta":
		// Conditional commit endpoints (#1402 project, #1471 task): same
		// criteria as the "project" Update — own team only. The middleware
		// cannot resolve project/task -> team (empty ResourceTeam
		// short-circuits requireSameTeam); the handler enforces team
		// equality after resolving the record.
		if req.Action == ActionGet || req.Action == ActionUpdate {
			return a.requireSameTeam(caller, req)
		}
		return deny(caller, req)

	case "audit":
		// Team leaders may read audit events of their own team (#1245),
		// same pattern as the worker/team read paths: the handler enforces
		// TeamMatches (?team= mandatory, cross-team hidden as 404,
		// anti-probing); unscoped reads are L1 only.
		if req.Action == ActionGet {
			return nil
		}
		return deny(caller, req)

	case "coding-runs":
		// Coding-run transcript visibility (read-only): team leaders read
		// their own team's coding-run transcripts. Not rejected cross-team
		// at the authorizer (anti-probing); the handler (visibleTaskPrefixes
		// + 404) hides cross-team runs as 404.
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}
		return deny(caller, req)

	case "knowledge":
		// Unified knowledge scopes: team leaders read their team's scopes.
		// The service knowledge ACL filters (hides out-of-scope as 404);
		// reindex remains L1-only.
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}
		return deny(caller, req)

	case "model-catalog":
		// Read-only platform model catalog; every authenticated role reads
		// the same capability directory. Writes stay L1.
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}
		return deny(caller, req)

	default:
		return deny(caller, req)
	}
}

func (a *Authorizer) authorizeTeamLeaderWorkerAction(caller *CallerIdentity, req AuthzRequest) error {
	switch req.Action {
	case ActionGet:
		return a.requireSameTeam(caller, req)
	case ActionList:
		return nil // handler filters by team
	case ActionStatus:
		return a.requireSameTeam(caller, req)
	case ActionReady:
		// A Leader is also a Worker runtime and must report its own startup.
		// This is not authority to change another Worker's lifecycle.
		if req.ResourceName == "" {
			return deny(caller, req)
		}
		return a.requireSelf(caller, req)
	// Deployment resource writes and lifecycle control belong to Admin/Manager.
	// ActionWorkerApproval, ActionRuntimeConfig and ActionWorkerTools
	// deliberately fall through to deny: team leaders are READ-ONLY for
	// worker approval, running-config, and tool settings (mirrors the
	// #1216 approval proxy).
	default:
		return deny(caller, req)
	}
}

func (a *Authorizer) authorizeWorker(caller *CallerIdentity, req AuthzRequest) error {
	switch req.ResourceKind {
	case "status":
		return nil

	case "memory":
		// Memory content authorization is the service Actor policy; the
		// controller admits the authenticated role and forwards its claims.
		switch req.Action {
		case ActionGet, ActionList, ActionCreate, ActionUpdate, ActionDelete:
			return nil
		}
		return deny(caller, req)

	case "worker":
		return a.authorizeWorkerSelfAction(caller, req)

	case "credentials":
		// Credential endpoints (STS + Matrix token refresh) are always
		// self-scoped: the issued token / refreshed credential is bound to the
		// calling worker, and these routes never embed a target ResourceName
		// (the handler uses caller.Username), so no requireSelf check is needed.
		if req.Action == ActionSTS || req.Action == ActionRefreshMatrixToken {
			return nil
		}
		return deny(caller, req)

	case "knowledge":
		// Unified knowledge scopes: a worker reads its own agent scope (the
		// service knowledge ACL enforces ownership and hides other scopes as
		// 404); reindex remains L1-only.
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}
		return deny(caller, req)

	case "model-catalog":
		// Read-only platform model catalog; the service returns shared
		// capability metadata only. Writes stay L1.
		if req.Action == ActionGet || req.Action == ActionList {
			return nil
		}
		return deny(caller, req)

	case "project-meta", "task-meta":
		// The two record writes opened to workers (#1402 project meta,
		// #1471 task meta): committing through the controller's strict
		// conditional endpoints (PUT /api/v1/projects/{id}/meta,
		// PUT /api/v1/tasks/{id}/meta). requireSameTeam rejects team-less
		// workers here; team EQUALITY is enforced in the handler — the
		// middleware cannot resolve record -> team, so ResourceTeam is empty
		// and the check would otherwise short-circuit.
		//
		// INVARIANT: "project"/"task" must never gain a case in this switch —
		// that would open pause/resume/replan/complete/cancel (registered as
		// ActionUpdate + "project" / "task") to every worker. Pinned by
		// TestAuthorizer_ProjectMetaCommit.
		if req.Action == ActionUpdate || req.Action == ActionGet {
			return a.requireSameTeam(caller, req)
		}
		return deny(caller, req)

	case "project-read":
		// Legacy project-scoped read routes: the handler's service project ACL
		// gate is authoritative (including the D11 worker self-read exception
		// on task routes). Only a same-team read reaches that gate; the legacy
		// "project" kind stays closed so lifecycle writes remain unavailable.
		if req.Action == ActionGet {
			return a.requireSameTeam(caller, req)
		}
		return deny(caller, req)

	default:
		return deny(caller, req)
	}
}

func (a *Authorizer) authorizeWorkerSelfAction(caller *CallerIdentity, req AuthzRequest) error {
	switch req.Action {
	case ActionReady:
		return a.requireSelf(caller, req)
	case ActionSTS:
		return a.requireSelf(caller, req)
	case ActionGet:
		return a.requireSelf(caller, req)
	case ActionStatus:
		return a.requireSelf(caller, req)
	default:
		return deny(caller, req)
	}
}

func (a *Authorizer) requireSameTeam(caller *CallerIdentity, req AuthzRequest) error {
	if caller.Team == "" && len(caller.Teams) == 0 {
		return fmt.Errorf("authorization denied: team-leader %q has no team", caller.Username)
	}
	if req.ResourceTeam != "" && !caller.TeamMatches(req.ResourceTeam) {
		return fmt.Errorf("authorization denied: team-leader %q cannot access resource in team %s",
			caller.Username, req.ResourceTeam)
	}
	return nil
}

func (a *Authorizer) requireSelf(caller *CallerIdentity, req AuthzRequest) error {
	if req.ResourceName != "" && req.ResourceName != caller.Username {
		return fmt.Errorf("authorization denied: %s %q cannot access resource %q",
			caller.Role, caller.Username, req.ResourceName)
	}
	return nil
}

func deny(caller *CallerIdentity, req AuthzRequest) error {
	return fmt.Errorf("authorization denied: %s %q cannot %s %s",
		caller.Role, caller.Username, req.Action, req.ResourceKind)
}
