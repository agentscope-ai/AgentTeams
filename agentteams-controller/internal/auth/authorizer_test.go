package auth

import (
	"strings"
	"testing"
)

func TestAuthorizer_AdminAllowsEverything(t *testing.T) {
	az := NewAuthorizer()
	caller := &CallerIdentity{Role: RoleAdmin, Username: "admin"}

	actions := []Action{ActionCreate, ActionUpdate, ActionDelete, ActionGet, ActionList, ActionWake, ActionSleep}
	for _, a := range actions {
		if err := az.Authorize(caller, AuthzRequest{Action: a, ResourceKind: "worker"}); err != nil {
			t.Errorf("admin should be allowed %s worker, got: %v", a, err)
		}
	}
}

func TestAuthorizer_ManagerAllowsEverything(t *testing.T) {
	az := NewAuthorizer()
	caller := &CallerIdentity{Role: RoleManager, Username: "manager"}

	if err := az.Authorize(caller, AuthzRequest{Action: ActionDelete, ResourceKind: "team", ResourceName: "alpha"}); err != nil {
		t.Errorf("manager should be allowed, got: %v", err)
	}
}

// TestAuthorizer_HumanScoped guards the L2 security boundary: an L2 human
// (RoleHuman) may read projects/teams/workers in scope, may update projects in
// scope (pause/resume/replan/lifecycle, code-level requireSameTeam), and may
// update workers in scope (self-service skill / MCP config — the middleware
// cannot resolve worker -> team, so the UpdateWorker handler enforces the real
// boundary). They must NOT create/delete workers, wake/sleep them, refresh
// credentials, or mutate teams.
func TestAuthorizer_HumanScoped(t *testing.T) {
	az := NewAuthorizer()
	caller := &CallerIdentity{Role: RoleHuman, Username: "alice", Teams: []string{"market-team"}}

	allowed := []AuthzRequest{
		{Action: ActionList, ResourceKind: "project"},
		{Action: ActionGet, ResourceKind: "project"},
		{Action: ActionUpdate, ResourceKind: "project", ResourceTeam: "market-team"},
		{Action: ActionList, ResourceKind: "team"},
		{Action: ActionGet, ResourceKind: "team"},
		{Action: ActionList, ResourceKind: "worker"},
		{Action: ActionGet, ResourceKind: "worker"},
		{Action: ActionUpdate, ResourceKind: "worker", ResourceTeam: "market-team"},
		{Action: ActionUpdate, ResourceKind: "worker"},
		{Action: ActionGet, ResourceKind: "status"},
		// W3②-rw: the knowledge base write action is allowed at the
		// authorizer level even cross-team (ResourceTeam filled by the
		// middleware) — a denial here would leak worker existence via 403
		// (anti-probing). The handler is the real boundary (404).
		{Action: ActionWorkspaceFilesWrite, ResourceKind: "worker"},
		{Action: ActionWorkspaceFilesWrite, ResourceKind: "worker", ResourceTeam: "another-team"},
		// Skill preload policy (QwenPaw 2.2.1): allowed at the authorizer
		// level even cross-team — the handler hides cross-team workers as
		// 404 (anti-probing); a denial here would leak worker existence.
		{Action: ActionWorkerSkillPreload, ResourceKind: "worker"},
		{Action: ActionWorkerSkillPreload, ResourceKind: "worker", ResourceTeam: "another-team"},
	}
	for _, req := range allowed {
		if err := az.Authorize(caller, req); err != nil {
			t.Errorf("L2 human should be allowed %s %s, got: %v", req.Action, req.ResourceKind, err)
		}
	}

	denied := []AuthzRequest{
		{Action: ActionCreate, ResourceKind: "worker"},
		{Action: ActionUpdate, ResourceKind: "worker", ResourceTeam: "another-team"},
		{Action: ActionDelete, ResourceKind: "worker"},
		{Action: ActionWake, ResourceKind: "worker"},
		{Action: ActionSleep, ResourceKind: "worker"},
		{Action: ActionRefreshMatrixToken, ResourceKind: "credentials"},
		{Action: ActionSTS, ResourceKind: "credentials"},
		{Action: ActionUpdate, ResourceKind: "project", ResourceTeam: "another-team"},
		{Action: ActionCreate, ResourceKind: "team"},
		{Action: ActionDelete, ResourceKind: "team"},
	}
	for _, req := range denied {
		if err := az.Authorize(caller, req); err == nil {
			t.Errorf("L2 human must be denied %s %s, got nil error", req.Action, req.ResourceKind)
		}
	}
}

func TestAuthorizer_SkillPublishRoles(t *testing.T) {
	a := NewAuthorizer()
	admin := &CallerIdentity{Role: RoleAdmin, Username: "admin"}
	manager := &CallerIdentity{Role: RoleManager, Username: "manager"}
	leader := &CallerIdentity{Role: RoleTeamLeader, Username: "market-lead", Team: "market-team"}
	human := &CallerIdentity{Role: RoleHuman, Username: "alice", Teams: []string{"market-team"}}
	worker := &CallerIdentity{Role: RoleWorker, Username: "market-dev", Team: "market-team"}
	req := AuthzRequest{Action: ActionSkillPublish, ResourceKind: "skills"}

	if err := a.Authorize(admin, req); err != nil {
		t.Errorf("admin skill-publish: denied: %v", err)
	}
	// The scope/team boundary (own team, scope=team only) is enforced in
	// the handler; the authorizer grants the action to L2 humans.
	if err := a.Authorize(human, req); err != nil {
		t.Errorf("human skill-publish: denied: %v", err)
	}
	// Leaders read their team's catalog (assign surface) but never publish
	// — denied at the authorizer AND re-checked in the handler.
	if err := a.Authorize(leader, req); err == nil {
		t.Error("leader skill-publish: allowed, want denied")
	}
	// The handler allows the platform Manager to upload deployment skills.
	if err := a.Authorize(manager, req); err != nil {
		t.Errorf("manager skill-publish: denied: %v", err)
	}
	if err := a.Authorize(worker, req); err == nil {
		t.Error("worker skill-publish: allowed, want denied")
	}
}

// TestAuthorizer_HumanUpdateAdminOnly guards the human permission-update
// boundary: only admin/manager may PUT /api/v1/humans/{name}.
func TestAuthorizer_HumanUpdateAdminOnly(t *testing.T) {
	az := NewAuthorizer()
	allowed := []CallerIdentity{
		{Role: RoleAdmin, Username: "admin"},
		{Role: RoleManager, Username: "manager"},
	}
	for i := range allowed {
		if err := az.Authorize(&allowed[i], AuthzRequest{Action: ActionUpdate, ResourceKind: "human", ResourceName: "alice"}); err != nil {
			t.Errorf("%s should be allowed to update humans, got: %v", allowed[i].Role, err)
		}
	}
	denied := []CallerIdentity{
		{Role: RoleTeamLeader, Username: "alpha-lead", Team: "alpha-team"},
		{Role: RoleHuman, Username: "alice", Teams: []string{"market-team"}},
		{Role: RoleWorker, Username: "alpha-dev", Team: "alpha-team"},
	}
	for i := range denied {
		if err := az.Authorize(&denied[i], AuthzRequest{Action: ActionUpdate, ResourceKind: "human", ResourceName: "alice"}); err == nil {
			t.Errorf("%s must be denied updating humans", denied[i].Role)
		}
	}
}

// TestAuthorizer_SkillsListOnly pins the skill catalog boundary: the skills
// resource is read-only and grants exactly ActionList — any other action
// (including ActionGet) is denied rather than defaulted.
func TestAuthorizer_SkillsListOnly(t *testing.T) {
	az := NewAuthorizer()
	roles := []*CallerIdentity{
		{Role: RoleHuman, Username: "alice", Teams: []string{"market-team"}},
		{Role: RoleTeamLeader, Username: "market-lead", Team: "market-team"},
	}
	for _, caller := range roles {
		if err := az.Authorize(caller, AuthzRequest{Action: ActionList, ResourceKind: "skills"}); err != nil {
			t.Errorf("%s: ActionList on skills should be allowed, got: %v", caller.Role, err)
		}
		for _, action := range []Action{ActionGet, ActionCreate, ActionUpdate, ActionDelete} {
			if err := az.Authorize(caller, AuthzRequest{Action: action, ResourceKind: "skills"}); err == nil {
				t.Errorf("%s: %s on skills must be denied, got nil error", caller.Role, action)
			}
		}
	}
}

func TestAuthorizer_TeamLeaderOwnTeam(t *testing.T) {
	az := NewAuthorizer()
	caller := &CallerIdentity{Role: RoleTeamLeader, Username: "alpha-lead", Team: "alpha-team"}

	allowedCases := []AuthzRequest{
		{Action: ActionGet, ResourceKind: "worker", ResourceName: "alpha-dev", ResourceTeam: "alpha-team"},
		{Action: ActionReady, ResourceKind: "worker", ResourceName: "alpha-lead", ResourceTeam: "alpha-team"},
		{Action: ActionStatus, ResourceKind: "worker", ResourceName: "alpha-dev", ResourceTeam: "alpha-team"},
		{Action: ActionList, ResourceKind: "worker"},
		{Action: ActionGet, ResourceKind: "status"},
	}
	for _, req := range allowedCases {
		if err := az.Authorize(caller, req); err != nil {
			t.Errorf("team-leader should be allowed %s %s, got: %v", req.Action, req.ResourceKind, err)
		}
	}
}

// TestAuthorizer_TeamLeaderHumanListOnly pins the Leader DM admission
// boundary: a Team Leader may list the Human registry (the handler scopes
// the rows to L1 humans, its own Team's admin/humanMembers and humans whose
// accessibleTeams covers that Team), but reading one Human or writing any
// Human stays admin/manager only. L2 humans remain outside the registry
// read, exactly as before.
func TestAuthorizer_TeamLeaderHumanListOnly(t *testing.T) {
	az := NewAuthorizer()
	leader := &CallerIdentity{Role: RoleTeamLeader, Username: "alpha-lead", Team: "alpha-team"}

	if err := az.Authorize(leader, AuthzRequest{Action: ActionList, ResourceKind: "human"}); err != nil {
		t.Errorf("team-leader list humans should be allowed: %v", err)
	}
	for _, action := range []Action{ActionGet, ActionCreate, ActionUpdate, ActionDelete} {
		if err := az.Authorize(leader, AuthzRequest{Action: action, ResourceKind: "human", ResourceName: "alice"}); err == nil {
			t.Errorf("team-leader %s human must be denied", action)
		}
	}

	// Admin/Manager keep full registry access.
	for _, role := range []string{RoleAdmin, RoleManager} {
		caller := &CallerIdentity{Role: role, Username: "operator"}
		if err := az.Authorize(caller, AuthzRequest{Action: ActionList, ResourceKind: "human"}); err != nil {
			t.Errorf("%s list humans should stay allowed: %v", role, err)
		}
		if err := az.Authorize(caller, AuthzRequest{Action: ActionUpdate, ResourceKind: "human", ResourceName: "alice"}); err != nil {
			t.Errorf("%s update humans should stay allowed: %v", role, err)
		}
	}

	// L2 humans were and remain denied the Human registry read.
	if err := az.Authorize(&CallerIdentity{Role: RoleHuman, Username: "alice", Teams: []string{"alpha-team"}},
		AuthzRequest{Action: ActionList, ResourceKind: "human"}); err == nil {
		t.Error("L2 human list humans should remain denied")
	}
}

func TestAuthorizer_GatewayResourceL1Only(t *testing.T) {
	az := NewAuthorizer()

	// L1 (admin/manager) has full access, including the read-only model list.
	for _, caller := range []*CallerIdentity{
		{Role: RoleAdmin, Username: "admin"},
		{Role: RoleManager, Username: "manager"},
	} {
		if err := az.Authorize(caller, AuthzRequest{Action: ActionGet, ResourceKind: "gateway"}); err != nil {
			t.Errorf("%s GET gateway should be allowed: %v", caller.Role, err)
		}
	}

	// Everyone below L1 is denied the gateway resource (incl. /api/v1/gateway/ai-routes).
	denied := []*CallerIdentity{
		{Role: RoleTeamLeader, Username: "alpha-lead", Team: "alpha-team"},
		{Role: RoleHuman, Username: "alice", Teams: []string{"market-team"}},
		{Role: RoleWorker, Username: "alice", WorkerName: "alice"},
	}
	for _, caller := range denied {
		if err := az.Authorize(caller, AuthzRequest{Action: ActionGet, ResourceKind: "gateway"}); err == nil {
			t.Errorf("%s GET gateway should be denied", caller.Role)
		}
	}
}

// TestAuthorizer_TeamLeaderSkillPreloadReadOnly pins the skill-preload
// boundary: team leaders stay read-only on the preload policy — the write
// action is denied at the authorizer level (authorizeTeamLeaderWorkerAction
// default), so the handler never runs and the caller gets an honest 403
// rather than a handler round trip. The read action keeps the usual
// same-team rule. The L2 human path (allowed at the authorizer level even
// cross-team, hidden by the handler as 404) is covered by
// TestAuthorizer_HumanScoped.
func TestAuthorizer_TeamLeaderSkillPreloadReadOnly(t *testing.T) {
	az := NewAuthorizer()
	caller := &CallerIdentity{Role: RoleTeamLeader, Username: "alpha-lead", Team: "alpha-team"}

	if err := az.Authorize(caller, AuthzRequest{Action: ActionWorkerSkillPreload, ResourceKind: "worker", ResourceName: "alpha-dev", ResourceTeam: "alpha-team"}); err == nil {
		t.Error("team-leader must be denied the skill-preload write on their own team (read-only)")
	}
	if err := az.Authorize(caller, AuthzRequest{Action: ActionGet, ResourceKind: "worker", ResourceName: "alpha-dev", ResourceTeam: "alpha-team"}); err != nil {
		t.Errorf("team-leader should keep read access on their own team, got: %v", err)
	}
}

func TestAuthorizer_TeamLeaderCrossTeamDenied(t *testing.T) {
	az := NewAuthorizer()
	caller := &CallerIdentity{Role: RoleTeamLeader, Username: "alpha-lead", Team: "alpha-team"}

	deniedCases := []AuthzRequest{
		{Action: ActionGet, ResourceKind: "worker", ResourceName: "beta-dev", ResourceTeam: "beta-team"},
		{Action: ActionReady, ResourceKind: "worker", ResourceName: "beta-dev", ResourceTeam: "beta-team"},
		{Action: ActionWake, ResourceKind: "worker", ResourceName: "beta-dev", ResourceTeam: "beta-team"},
		{Action: ActionDelete, ResourceKind: "team", ResourceName: "beta-team"},
		{Action: ActionGateway, ResourceKind: "gateway"},
	}
	for _, req := range deniedCases {
		if err := az.Authorize(caller, req); err == nil {
			t.Errorf("team-leader cross-team %s %s should be denied", req.Action, req.ResourceKind)
		}
	}
}

func TestAuthorizer_WorkerSelfOnly(t *testing.T) {
	az := NewAuthorizer()
	caller := &CallerIdentity{Role: RoleWorker, Username: "alice", WorkerName: "alice"}

	// Self-actions should be allowed
	selfAllowed := []AuthzRequest{
		{Action: ActionReady, ResourceKind: "worker", ResourceName: "alice"},
		{Action: ActionSTS, ResourceKind: "worker", ResourceName: "alice"},
		{Action: ActionGet, ResourceKind: "worker", ResourceName: "alice"},
		{Action: ActionStatus, ResourceKind: "worker", ResourceName: "alice"},
		{Action: ActionGet, ResourceKind: "status"},
	}
	for _, req := range selfAllowed {
		if err := az.Authorize(caller, req); err != nil {
			t.Errorf("worker self %s %s should be allowed, got: %v", req.Action, req.ResourceKind, err)
		}
	}

	// Other worker's resources should be denied
	otherDenied := []AuthzRequest{
		{Action: ActionReady, ResourceKind: "worker", ResourceName: "bob"},
		{Action: ActionSTS, ResourceKind: "worker", ResourceName: "bob"},
		{Action: ActionGet, ResourceKind: "worker", ResourceName: "bob"},
	}
	for _, req := range otherDenied {
		if err := az.Authorize(caller, req); err == nil {
			t.Errorf("worker accessing other %s %s %s should be denied", req.Action, req.ResourceKind, req.ResourceName)
		}
	}
}

func TestAuthorizer_WorkerCannotMutate(t *testing.T) {
	az := NewAuthorizer()
	caller := &CallerIdentity{Role: RoleWorker, Username: "alice", WorkerName: "alice"}

	mutations := []AuthzRequest{
		{Action: ActionCreate, ResourceKind: "worker"},
		{Action: ActionUpdate, ResourceKind: "worker", ResourceName: "alice"},
		{Action: ActionDelete, ResourceKind: "worker", ResourceName: "alice"},
		{Action: ActionWake, ResourceKind: "worker", ResourceName: "alice"},
		{Action: ActionCreate, ResourceKind: "team"},
	}
	for _, req := range mutations {
		if err := az.Authorize(caller, req); err == nil {
			t.Errorf("worker should not be allowed %s %s", req.Action, req.ResourceKind)
		}
	}
}

// TestAuthorizer_WorkerCredentialsRefreshMatrixToken covers the self-scoped
// POST /api/v1/credentials/matrix-token route: a Worker must be able to
// refresh its own Matrix token (the handler uses caller.Username, the route
// never embeds a target ResourceName) and must still be allowed STS, while
// other credential actions are denied. Previously this route landed in the
// "credentials" branch which only permitted ActionSTS, so the worker could
// not recover from a Matrix 401.
func TestAuthorizer_WorkerCredentialsRefreshMatrixToken(t *testing.T) {
	az := NewAuthorizer()
	caller := &CallerIdentity{Role: RoleWorker, Username: "alice", WorkerName: "alice"}

	allowed := []AuthzRequest{
		{Action: ActionRefreshMatrixToken, ResourceKind: "credentials"},
		{Action: ActionSTS, ResourceKind: "credentials"},
	}
	for _, req := range allowed {
		if err := az.Authorize(caller, req); err != nil {
			t.Errorf("worker should be allowed %s credentials, got: %v", req.Action, err)
		}
	}

	// ActionRefreshMatrixToken is credentials-scoped only (it refreshes the
	// caller's own Matrix token via the credentials route); it is not a worker
	// resource action, so a worker-kind request is denied.
	if err := az.Authorize(caller, AuthzRequest{Action: ActionRefreshMatrixToken, ResourceKind: "worker", ResourceName: "alice"}); err == nil {
		t.Error("worker refresh-matrix-token on worker kind should be denied (credentials-scoped action)")
	}

	// Other credential actions remain denied.
	denied := []AuthzRequest{
		{Action: ActionCreate, ResourceKind: "credentials"},
		{Action: ActionGet, ResourceKind: "credentials"},
		{Action: ActionDelete, ResourceKind: "credentials"},
	}
	for _, req := range denied {
		if err := az.Authorize(caller, req); err == nil {
			t.Errorf("worker should be denied %s credentials", req.Action)
		}
	}
}

// TestAuthorizer_TeamLeaderCredentialsRefreshMatrixToken ensures a team leader
// can also self-refresh its Matrix token via the same self-scoped credential route.
func TestAuthorizer_TeamLeaderCredentialsRefreshMatrixToken(t *testing.T) {
	az := NewAuthorizer()
	caller := &CallerIdentity{Role: RoleTeamLeader, Username: "alpha-lead", Team: "alpha-team"}

	allowed := []AuthzRequest{
		{Action: ActionRefreshMatrixToken, ResourceKind: "credentials"},
		{Action: ActionSTS, ResourceKind: "credentials"},
	}
	for _, req := range allowed {
		if err := az.Authorize(caller, req); err != nil {
			t.Errorf("team-leader should be allowed %s credentials, got: %v", req.Action, err)
		}
	}

	if err := az.Authorize(caller, AuthzRequest{Action: ActionGet, ResourceKind: "credentials"}); err == nil {
		t.Error("team-leader should be denied get credentials")
	}
}

func TestAuthorizer_NilCaller(t *testing.T) {
	az := NewAuthorizer()
	if err := az.Authorize(nil, AuthzRequest{Action: ActionGet, ResourceKind: "worker"}); err == nil {
		t.Error("nil caller should be denied")
	}
}

func TestAuthorizer_TeamLeaderProjectAccess(t *testing.T) {
	az := NewAuthorizer()
	caller := &CallerIdentity{Role: RoleTeamLeader, Username: "alpha-lead", Team: "alpha-team"}

	allowed := []AuthzRequest{
		{Action: ActionList, ResourceKind: "project"},
		{Action: ActionGet, ResourceKind: "project", ResourceName: "p1", ResourceTeam: "alpha-team"},
		{Action: ActionUpdate, ResourceKind: "project", ResourceName: "p1", ResourceTeam: "alpha-team"},
	}
	for _, req := range allowed {
		if err := az.Authorize(caller, req); err != nil {
			t.Errorf("team-leader should be allowed %s %s, got: %v", req.Action, req.ResourceKind, err)
		}
	}

	denied := []AuthzRequest{
		{Action: ActionGet, ResourceKind: "project", ResourceName: "p2", ResourceTeam: "beta-team"},
		{Action: ActionUpdate, ResourceKind: "project", ResourceName: "p2", ResourceTeam: "beta-team"},
		{Action: ActionDelete, ResourceKind: "project", ResourceName: "p1", ResourceTeam: "alpha-team"},
	}
	for _, req := range denied {
		if err := az.Authorize(caller, req); err == nil {
			t.Errorf("team-leader %s %s should be denied", req.Action, req.ResourceKind)
		}
	}
}

func TestAuthorizer_WorkerProjectDenied(t *testing.T) {
	az := NewAuthorizer()
	caller := &CallerIdentity{Role: RoleWorker, Username: "alpha-dev", Team: "alpha-team"}
	for _, req := range []AuthzRequest{
		{Action: ActionList, ResourceKind: "project"},
		{Action: ActionGet, ResourceKind: "project", ResourceName: "p1", ResourceTeam: "alpha-team"},
	} {
		if err := az.Authorize(caller, req); err == nil {
			t.Errorf("worker %s %s should be denied", req.Action, req.ResourceKind)
		}
	}
}

func TestAuthorizer_WorkerApproval_W8Boundary(t *testing.T) {
	az := NewAuthorizer()
	human := &CallerIdentity{Role: RoleHuman, Username: "alice", Teams: []string{"market-team"}}

	// like ActionGet, the approval write is allowed at the authorizer
	// even cross-team, so the handler can hide it as 404 — a 403 from the
	// middleware would let a scoped caller probe which workers exist in
	// other teams. The handler is the real boundary.
	for _, req := range []AuthzRequest{
		{Action: ActionWorkerApproval, ResourceKind: "worker", ResourceName: "market-analyst", ResourceTeam: "market-team"},
		{Action: ActionWorkerApproval, ResourceKind: "worker", ResourceName: "biz-analyst", ResourceTeam: "biz-team"},
	} {
		if err := az.Authorize(human, req); err != nil {
			t.Errorf("L2 human approval write %s/%s should be allowed at the authorizer (handler hides cross-team as 404), got: %v", req.ResourceName, req.ResourceTeam, err)
		}
	}

	// The leader is read-only on the approval API: the write action is
	// denied (their reads still go through ActionGet).
	leader := &CallerIdentity{Role: RoleTeamLeader, Username: "market-analyst", Team: "market-team"}
	if err := az.Authorize(leader, AuthzRequest{Action: ActionWorkerApproval, ResourceKind: "worker", ResourceName: "market-analyst", ResourceTeam: "market-team"}); err == nil {
		t.Error("team-leader approval write should be denied (read-only)")
	}

	// Workers never expose the approval action on their own resources.
	worker := &CallerIdentity{Role: RoleWorker, Username: "market-analyst", WorkerName: "market-analyst"}
	if err := az.Authorize(worker, AuthzRequest{Action: ActionWorkerApproval, ResourceKind: "worker", ResourceName: "market-analyst"}); err == nil {
		t.Error("worker self approval write should be denied")
	}
}

// TestAuthorize_RuntimeConfig pins the decision for the qwenpaw
// running-config proxy writes: the L2 human write action is allowed at the
// authorizer even cross-team (the handler hides it as 404 — a 403 from the
// middleware would let a scoped caller probe which workers exist in other
// teams); team leaders are read-only (write denied, read via ActionGet);
// workers are denied outright.
func TestAuthorize_RuntimeConfig(t *testing.T) {
	az := NewAuthorizer()
	human := &CallerIdentity{Role: RoleHuman, Username: "alice", Teams: []string{"market-team"}}

	for _, req := range []AuthzRequest{
		{Action: ActionRuntimeConfig, ResourceKind: "worker", ResourceName: "market-analyst", ResourceTeam: "market-team"},
		{Action: ActionRuntimeConfig, ResourceKind: "worker", ResourceName: "biz-analyst", ResourceTeam: "biz-team"},
	} {
		if err := az.Authorize(human, req); err != nil {
			t.Errorf("L2 human runtime-config write %s/%s should be allowed at the authorizer (handler hides cross-team as 404), got: %v", req.ResourceName, req.ResourceTeam, err)
		}
	}

	// The leader is read-only on the running-config API: the write action is
	// denied, the read still goes through ActionGet.
	leader := &CallerIdentity{Role: RoleTeamLeader, Username: "market-analyst", Team: "market-team"}
	if err := az.Authorize(leader, AuthzRequest{Action: ActionRuntimeConfig, ResourceKind: "worker", ResourceName: "market-analyst", ResourceTeam: "market-team"}); err == nil {
		t.Error("team-leader runtime-config write should be denied (read-only)")
	}
	if err := az.Authorize(leader, AuthzRequest{Action: ActionGet, ResourceKind: "worker", ResourceName: "market-analyst", ResourceTeam: "market-team"}); err != nil {
		t.Errorf("team-leader runtime-config read should be allowed (same team), got: %v", err)
	}

	// Workers never expose the runtime-config action on their own resources.
	worker := &CallerIdentity{Role: RoleWorker, Username: "market-analyst", WorkerName: "market-analyst"}
	if err := az.Authorize(worker, AuthzRequest{Action: ActionRuntimeConfig, ResourceKind: "worker", ResourceName: "market-analyst"}); err == nil {
		t.Error("worker self runtime-config write should be denied")
	}
}

func TestAuthorizer_WorkerTools_W8Boundary(t *testing.T) {
	az := NewAuthorizer()
	human := &CallerIdentity{Role: RoleHuman, Username: "alice", Teams: []string{"alpha-team"}}
	leader := &CallerIdentity{Role: RoleTeamLeader, Username: "alpha-lead", Team: "alpha-team"}
	worker := &CallerIdentity{Role: RoleWorker, Username: "alpha-dev", WorkerName: "alpha-dev"}

	// 1. L2 human writing a CROSS-team worker: allowed at the authorizer
	// (so the handler can hide it as 404 — the anti-probing contract);
	// the in-scope write is allowed as well.
	for _, req := range []AuthzRequest{
		{Action: ActionWorkerTools, ResourceKind: "worker", ResourceName: "beta-dev", ResourceTeam: "beta-team"},
		{Action: ActionWorkerTools, ResourceKind: "worker", ResourceName: "alpha-dev", ResourceTeam: "alpha-team"},
	} {
		if err := az.Authorize(human, req); err != nil {
			t.Errorf("L2 human %s on worker %q should be allowed at the authorizer, got: %v", req.Action, req.ResourceName, err)
		}
	}

	// 2. Team leader: the write is READ-ONLY-denied (same-team or not),
	// while the list read (ActionGet) stays allowed.
	if err := az.Authorize(leader, AuthzRequest{Action: ActionWorkerTools, ResourceKind: "worker", ResourceName: "alpha-dev", ResourceTeam: "alpha-team"}); err == nil {
		t.Error("team-leader worker-tools write should be denied (read-only)")
	}
	if err := az.Authorize(leader, AuthzRequest{Action: ActionGet, ResourceKind: "worker", ResourceName: "alpha-dev", ResourceTeam: "alpha-team"}); err != nil {
		t.Errorf("team-leader worker-tools read should be allowed, got: %v", err)
	}

	// 3. Worker role: denied by default.
	if err := az.Authorize(worker, AuthzRequest{Action: ActionWorkerTools, ResourceKind: "worker", ResourceName: "alpha-dev", ResourceTeam: "alpha-team"}); err == nil {
		t.Error("worker self tool write should be denied")
	}
}

// TestAuthorizer_AuditRead pins the audit route's role matrix (#1245):
// L2 humans and team leaders may read at the authorizer level (the handler
// is the team-scope boundary: ?team= mandatory, cross-team 404,
// anti-probing); workers are denied; admin/manager pass by role baseline.
func TestAuthorizer_AuditRead(t *testing.T) {
	az := NewAuthorizer()

	human := &CallerIdentity{Role: RoleHuman, Username: "alice", Teams: []string{"market-team"}}
	if err := az.Authorize(human, AuthzRequest{Action: ActionGet, ResourceKind: "audit"}); err != nil {
		t.Errorf("L2 human audit read should be allowed at the authorizer (handler enforces team scope), got: %v", err)
	}
	if err := az.Authorize(human, AuthzRequest{Action: ActionUpdate, ResourceKind: "audit"}); err == nil {
		t.Error("L2 human audit write should be denied")
	}

	leader := &CallerIdentity{Role: RoleTeamLeader, Username: "market-lead", Team: "market-team"}
	if err := az.Authorize(leader, AuthzRequest{Action: ActionGet, ResourceKind: "audit"}); err != nil {
		t.Errorf("team-leader audit read should be allowed at the authorizer, got: %v", err)
	}
	if err := az.Authorize(leader, AuthzRequest{Action: ActionList, ResourceKind: "audit"}); err == nil {
		t.Error("team-leader audit list should be denied (the route is ActionGet only)")
	}

	worker := &CallerIdentity{Role: RoleWorker, Username: "market-dev", WorkerName: "market-dev", Team: "market-team"}
	if err := az.Authorize(worker, AuthzRequest{Action: ActionGet, ResourceKind: "audit"}); err == nil {
		t.Error("worker audit read should be denied")
	}
}

// TestAuthorizer_HumanL3WriteDenied pins the middleware-level probe for L3
// (worker-scoped) humans: every worker WRITE action is denied at the
// authorizer — even with an empty ResourceTeam (where an in-team L2 human
// would pass and be enforced by the handler), because L3 identities carry
// no teams at all (Q2: L3 is read-only). Reads stay allowed at this layer;
// the handler applies the accessibleWorkers filter.
func TestAuthorizer_HumanL3WriteDenied(t *testing.T) {
	az := NewAuthorizer()
	l3 := &CallerIdentity{Role: RoleHuman, Username: "viewer", AccessibleWorkers: []string{"market-analyst"}}

	readsAllowed := []AuthzRequest{
		{Action: ActionList, ResourceKind: "worker"},
		{Action: ActionGet, ResourceKind: "worker", ResourceTeam: "market-team"},
	}
	for _, req := range readsAllowed {
		if err := az.Authorize(l3, req); err != nil {
			t.Errorf("L3 human should be allowed %s %s at the authorizer (handler filters), got: %v",
				req.Action, req.ResourceKind, err)
		}
	}

	// ActionUpdate on worker goes through requireSameTeam: the L3 identity
	// carries no teams at all, so the rejection is the uniform no-team
	// denial regardless of the target team (no per-target variance to
	// probe).
	for _, req := range []AuthzRequest{
		{Action: ActionUpdate, ResourceKind: "worker"},
		{Action: ActionUpdate, ResourceKind: "worker", ResourceTeam: "market-team"},
	} {
		if err := az.Authorize(l3, req); err == nil {
			t.Errorf("L3 human must be denied %s %s (read-only), got nil error", req.Action, req.ResourceKind)
		} else if !strings.Contains(err.Error(), "no team") {
			t.Errorf("L3 update denial reason = %q, want the no-team rejection (uniform for every target)", err)
		}
	}

	// The remaining write actions are denied by the plain default; only the
	// outcome (denied) is the contract, not the message.
	for _, req := range []AuthzRequest{
		{Action: ActionCreate, ResourceKind: "worker"},
		{Action: ActionDelete, ResourceKind: "worker"},
		{Action: ActionWake, ResourceKind: "worker"},
		{Action: ActionSleep, ResourceKind: "worker"},
		{Action: ActionRefreshMatrixToken, ResourceKind: "credentials"},
	} {
		if err := az.Authorize(l3, req); err == nil {
			t.Errorf("L3 human must be denied %s %s (read-only), got nil error", req.Action, req.ResourceKind)
		}
	}
}

// TestAuthorizer_CodingRunsScoped pins the coding-run transcript visibility
// boundary (GET /api/v1/coding-runs): L2 humans and team leaders READ (the
// handler enforces the team-scope boundary and hides cross-team as 404 —
// anti-probing); workers are denied (they run the CLIs, they don't read
// transcripts through the API). This is what the handler's visibleTaskPrefixes
// L2 logic depends on — without the "coding-runs" case here, L2 callers are
// denied at the authorizer and never reach the handler.
func TestAuthorizer_CodingRunsScoped(t *testing.T) {
	az := NewAuthorizer()
	for _, caller := range []*CallerIdentity{
		{Role: RoleHuman, Username: "alice", Teams: []string{"market-team"}},
		{Role: RoleTeamLeader, Username: "lead", Team: "market-team"},
	} {
		for _, a := range []Action{ActionGet, ActionList} {
			if err := az.Authorize(caller, AuthzRequest{Action: a, ResourceKind: "coding-runs"}); err != nil {
				t.Errorf("%s %s coding-runs should be allowed, got: %v", caller.Role, a, err)
			}
		}
	}
	if err := az.Authorize(&CallerIdentity{Role: RoleWorker, Username: "w", WorkerName: "w"},
		AuthzRequest{Action: ActionGet, ResourceKind: "coding-runs"}); err == nil {
		t.Errorf("worker should NOT be allowed to read coding-runs")
	}
}

// TestAuthorizer_KnowledgeScoped pins the unified knowledge route guard
// (GET /api/v1/knowledge/*): L1 (Admin/Manager) bypasses this switch, while
// L2/L3 humans, team leaders and workers may READ scopes and the service
// knowledge ACL filters the result (out-of-scope answers 404, anti-probing).
// Reindex (ActionUpdate) stays L1-only for every other role.
func TestAuthorizer_KnowledgeScoped(t *testing.T) {
	az := NewAuthorizer()
	readers := []*CallerIdentity{
		{Role: RoleHuman, Username: "alice", Teams: []string{"market-team"}},
		{Role: RoleTeamLeader, Username: "lead", Team: "market-team"},
		{Role: RoleWorker, Username: "w", WorkerName: "w"},
	}
	for _, caller := range readers {
		for _, a := range []Action{ActionGet, ActionList} {
			if err := az.Authorize(caller, AuthzRequest{Action: a, ResourceKind: "knowledge"}); err != nil {
				t.Errorf("%s %s knowledge should be allowed, got: %v", caller.Role, a, err)
			}
		}
		if err := az.Authorize(caller, AuthzRequest{Action: ActionUpdate, ResourceKind: "knowledge"}); err == nil {
			t.Errorf("%s should NOT be allowed to reindex knowledge", caller.Role)
		}
	}
	for _, caller := range []*CallerIdentity{
		{Role: RoleAdmin, Username: "admin"},
		{Role: RoleManager, Username: "manager"},
	} {
		if err := az.Authorize(caller, AuthzRequest{Action: ActionUpdate, ResourceKind: "knowledge"}); err != nil {
			t.Errorf("L1 %s should be allowed to reindex knowledge, got: %v", caller.Role, err)
		}
	}
}

// TestAuthorizer_ModelCatalogRead pins the ATHP-MODEL read guard: the
// platform model catalog is a global capability directory, so every
// authenticated role may GET/LIST it; writes stay L1 (admin/manager).
func TestAuthorizer_ModelCatalogRead(t *testing.T) {
	az := NewAuthorizer()
	readers := []*CallerIdentity{
		{Role: RoleAdmin, Username: "admin"},
		{Role: RoleManager, Username: "manager"},
		{Role: RoleHuman, Username: "alice", Teams: []string{"market-team"}},
		{Role: RoleTeamLeader, Username: "lead", Team: "market-team"},
		{Role: RoleWorker, Username: "w", WorkerName: "w"},
	}
	for _, caller := range readers {
		for _, action := range []Action{ActionGet, ActionList} {
			if err := az.Authorize(caller, AuthzRequest{Action: action, ResourceKind: "model-catalog"}); err != nil {
				t.Errorf("%s %s model-catalog should be allowed, got: %v", caller.Role, action, err)
			}
		}
	}
	for _, caller := range []*CallerIdentity{
		{Role: RoleHuman, Username: "alice", Teams: []string{"market-team"}},
		{Role: RoleTeamLeader, Username: "lead", Team: "market-team"},
		{Role: RoleWorker, Username: "w", WorkerName: "w"},
	} {
		if err := az.Authorize(caller, AuthzRequest{Action: ActionUpdate, ResourceKind: "model-catalog"}); err == nil {
			t.Errorf("%s must not write the model catalog", caller.Role)
		}
	}
	// The future L1 write surface is already open to admin/manager in the
	// role matrix (top-level bypass).
	for _, caller := range []*CallerIdentity{
		{Role: RoleAdmin, Username: "admin"},
		{Role: RoleManager, Username: "manager"},
	} {
		if err := az.Authorize(caller, AuthzRequest{Action: ActionUpdate, ResourceKind: "model-catalog"}); err != nil {
			t.Errorf("L1 %s should be allowed to update model catalog, got: %v", caller.Role, err)
		}
	}
}

// TestAuthorizer_ProjectMetaCommit guards the #1402 conditional commit
// boundary (PUT /api/v1/projects/{id}/meta, kind "project-meta"):
// admin/manager always; human and team leader under the same criteria as
// "project" Update; worker on the single project-kind write opened to it —
// while "project" Update stays closed to workers (adding a "project" case
// to authorizeWorker would open pause/resume/replan/complete/cancel).
func TestAuthorizer_ProjectMetaCommit(t *testing.T) {
	az := NewAuthorizer()
	admin := &CallerIdentity{Role: RoleAdmin, Username: "admin"}
	manager := &CallerIdentity{Role: RoleManager, Username: "manager"}
	leader := &CallerIdentity{Role: RoleTeamLeader, Username: "alpha-lead", Team: "alpha-team"}
	human := &CallerIdentity{Role: RoleHuman, Username: "alice", Teams: []string{"alpha-team"}}
	workerSame := &CallerIdentity{Role: RoleWorker, Username: "alpha-dev", Team: "alpha-team"}
	workerNone := &CallerIdentity{Role: RoleWorker, Username: "standalone-dev"}

	allowed := []struct {
		caller *CallerIdentity
		req    AuthzRequest
	}{
		// Admin/manager: full access (top-level switch).
		{admin, AuthzRequest{Action: ActionUpdate, ResourceKind: "project-meta", ResourceName: "p1"}},
		{manager, AuthzRequest{Action: ActionUpdate, ResourceKind: "project-meta", ResourceName: "p1"}},
		// Human / team leader: same criteria as "project" Update. The
		// middleware cannot resolve project -> team, so the request carries
		// an empty ResourceTeam and requireSameTeam passes at this layer;
		// the handler enforces team equality (the real boundary).
		{human, AuthzRequest{Action: ActionUpdate, ResourceKind: "project-meta", ResourceName: "p1"}},
		{leader, AuthzRequest{Action: ActionUpdate, ResourceKind: "project-meta", ResourceName: "p1"}},
		// Worker: the single project-kind write opened to it (#1402).
		{workerSame, AuthzRequest{Action: ActionUpdate, ResourceKind: "project-meta", ResourceName: "p1"}},
	}
	for _, tc := range allowed {
		if err := az.Authorize(tc.caller, tc.req); err != nil {
			t.Errorf("%s %s: want project-meta Update allowed, got: %v", tc.caller.Role, tc.caller.Username, err)
		}
	}

	denied := []struct {
		caller *CallerIdentity
		req    AuthzRequest
		why    string
	}{
		// Team-less worker: requireSameTeam denies.
		{workerNone, AuthzRequest{Action: ActionUpdate, ResourceKind: "project-meta", ResourceName: "p1"},
			"teamless worker"},
		// Cross-team resource (populated ResourceTeam): requireSameTeam
		// denies whenever the middleware CAN resolve the team.
		{workerSame, AuthzRequest{Action: ActionUpdate, ResourceKind: "project-meta", ResourceName: "p2", ResourceTeam: "beta-team"},
			"worker cross-team"},
		{leader, AuthzRequest{Action: ActionUpdate, ResourceKind: "project-meta", ResourceName: "p2", ResourceTeam: "beta-team"},
			"leader cross-team"},
		{human, AuthzRequest{Action: ActionUpdate, ResourceKind: "project-meta", ResourceName: "p2", ResourceTeam: "beta-team"},
			"human cross-team"},
		// Other actions on record kinds stay closed.
		{workerSame, AuthzRequest{Action: ActionList, ResourceKind: "project-meta"},
			"worker list project-meta"},
		{leader, AuthzRequest{Action: ActionDelete, ResourceKind: "project-meta", ResourceName: "p1"},
			"leader delete project-meta"},
		// REGRESSION NAIL: "project" Update stays closed to workers — this
		// is pause/resume/replan/complete/cancel.
		{workerSame, AuthzRequest{Action: ActionUpdate, ResourceKind: "project", ResourceName: "p1"},
			"worker update project"},
		{workerNone, AuthzRequest{Action: ActionUpdate, ResourceKind: "project", ResourceName: "p1"},
			"teamless worker update project"},
	}
	for _, tc := range denied {
		if err := az.Authorize(tc.caller, tc.req); err == nil {
			t.Errorf("%s: want deny, got allow", tc.why)
		}
	}
}

// TestAuthorizer_ProjectReadKind pins the narrow route kind used by the
// legacy project-scoped read routes: workers may reach the handler gate for a
// same-team read (where the service project ACL and D11 decide), while the
// legacy "project" kind stays closed so lifecycle writes are unaffected.
func TestAuthorizer_ProjectReadKind(t *testing.T) {
	az := NewAuthorizer()
	allowed := []*CallerIdentity{
		{Role: RoleAdmin, Username: "admin"},
		{Role: RoleManager, Username: "manager"},
		{Role: RoleTeamLeader, Username: "alpha-lead", Team: "alpha-team"},
		{Role: RoleHuman, Username: "alice", Teams: []string{"alpha-team"}},
		{Role: RoleWorker, Username: "worker-cr", WorkerName: "worker-cr", Team: "alpha-team"},
	}
	for _, caller := range allowed {
		req := AuthzRequest{Action: ActionGet, ResourceKind: "project-read", ResourceName: "p1"}
		if err := az.Authorize(caller, req); err != nil {
			t.Errorf("%s %s project-read get: want allow, got %v", caller.Role, caller.Username, err)
		}
	}
	denied := []struct {
		name   string
		caller *CallerIdentity
		req    AuthzRequest
	}{
		{name: "teamless worker", caller: &CallerIdentity{Role: RoleWorker, Username: "solo"}, req: AuthzRequest{Action: ActionGet, ResourceKind: "project-read", ResourceName: "p1"}},
		{name: "worker cross-team", caller: &CallerIdentity{Role: RoleWorker, Username: "worker-cr", Team: "alpha-team"}, req: AuthzRequest{Action: ActionGet, ResourceKind: "project-read", ResourceName: "p2", ResourceTeam: "beta-team"}},
		{name: "worker project-read update", caller: &CallerIdentity{Role: RoleWorker, Username: "worker-cr", Team: "alpha-team"}, req: AuthzRequest{Action: ActionUpdate, ResourceKind: "project-read", ResourceName: "p1"}},
		{name: "worker project get", caller: &CallerIdentity{Role: RoleWorker, Username: "worker-cr", Team: "alpha-team"}, req: AuthzRequest{Action: ActionGet, ResourceKind: "project", ResourceName: "p1"}},
		{name: "worker project update", caller: &CallerIdentity{Role: RoleWorker, Username: "worker-cr", Team: "alpha-team"}, req: AuthzRequest{Action: ActionUpdate, ResourceKind: "project", ResourceName: "p1"}},
	}
	for _, tc := range denied {
		if err := az.Authorize(tc.caller, tc.req); err == nil {
			t.Errorf("%s: want deny, got allow", tc.name)
		}
	}
}

func TestAuthorizer_WorkerReadsCoordinationStateWithinTeam(t *testing.T) {
	az := NewAuthorizer()
	worker := &CallerIdentity{Role: RoleWorker, Username: "alpha-dev", Team: "alpha"}
	for _, kind := range []string{"project-meta", "task-meta"} {
		for _, team := range []string{"", "alpha"} {
			if err := az.Authorize(worker, AuthzRequest{Action: ActionGet, ResourceKind: kind, ResourceTeam: team}); err != nil {
				t.Fatalf("worker cannot read %s in own team: %v", kind, err)
			}
		}
		if err := az.Authorize(worker, AuthzRequest{Action: ActionGet, ResourceKind: kind, ResourceTeam: "beta"}); err == nil {
			t.Fatalf("worker read crossed team boundary for %s", kind)
		}
		if err := az.Authorize(&CallerIdentity{Role: RoleWorker, Username: "standalone"}, AuthzRequest{Action: ActionGet, ResourceKind: kind}); err == nil {
			t.Fatalf("team-less worker read %s", kind)
		}
	}
}

func TestAuthorizer_KnowledgeReadAllowedForScopedRoles(t *testing.T) {
	az := NewAuthorizer()
	cases := []*CallerIdentity{
		{Role: RoleHuman, Username: "l2", Teams: []string{"deepteam"}},
		{Role: RoleTeamLeader, Username: "leader", Team: "deepteam"},
		{Role: RoleWorker, Username: "worker", WorkerName: "w1", Team: "deepteam"},
	}
	for _, caller := range cases {
		for _, action := range []Action{ActionList, ActionGet} {
			if err := az.Authorize(caller, AuthzRequest{Action: action, ResourceKind: "knowledge"}); err != nil {
				t.Errorf("%s knowledge %s denied: %v", caller.Role, action, err)
			}
		}
		if err := az.Authorize(caller, AuthzRequest{Action: ActionUpdate, ResourceKind: "knowledge"}); err == nil {
			t.Errorf("%s knowledge update must remain L1-only", caller.Role)
		}
		// Memory policy lives in the service Actor gate: the controller admits
		// the authenticated role, including scoped writes, and forwards claims.
		for _, action := range []Action{ActionList, ActionGet, ActionCreate, ActionUpdate, ActionDelete} {
			if err := az.Authorize(caller, AuthzRequest{Action: action, ResourceKind: "memory"}); err != nil {
				t.Errorf("%s memory %s denied: %v", caller.Role, action, err)
			}
		}
	}
}

func TestAuthorizer_L2CreationGrants(t *testing.T) {
	az := NewAuthorizer()
	plain := &CallerIdentity{Role: RoleHuman, Username: "alice", HumanPermissionLevel: 2, Teams: []string{"alpha"}}
	flagged := &CallerIdentity{
		Role: RoleHuman, Username: "bob", HumanPermissionLevel: 2, Teams: []string{"alpha"},
		CanCreateTeams: true, MaxTeams: 2, CanCreateWorkers: true, MaxWorkers: 1,
	}
	for _, req := range []AuthzRequest{
		{Action: ActionCreate, ResourceKind: "team"},
		{Action: ActionCreate, ResourceKind: "worker"},
	} {
		if err := az.Authorize(plain, req); err == nil {
			t.Errorf("plain L2 should be denied %s %s", req.Action, req.ResourceKind)
		}
		if err := az.Authorize(flagged, req); err != nil {
			t.Errorf("flagged L2 should be allowed %s %s, got: %v", req.Action, req.ResourceKind, err)
		}
	}
	// Creation grants do not widen update/delete authority.
	for _, req := range []AuthzRequest{
		{Action: ActionDelete, ResourceKind: "team"},
		{Action: ActionDelete, ResourceKind: "worker"},
	} {
		if err := az.Authorize(flagged, req); err == nil {
			t.Errorf("flagged L2 should still be denied %s %s", req.Action, req.ResourceKind)
		}
	}
}
