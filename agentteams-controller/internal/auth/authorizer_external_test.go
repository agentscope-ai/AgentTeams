package auth

import "testing"

// TestAuthorizer_ExternalAgentMatrix pins the least-privilege matrix for the
// owner-bound external assistant: read its owner's teams/projects/tasks and
// create/update/progress/submit tasks; human/owner actions, approvals,
// member/credential management, team admin and other teams are denied.
func TestAuthorizer_ExternalAgentMatrix(t *testing.T) {
	az := NewAuthorizer()
	caller := &CallerIdentity{
		Role:         RoleExternalAgent,
		Username:     "assistant",
		Teams:        []string{"alpha"},
		OwnerHuman:   "alice",
		OnBehalfOf:   "alice",
		MatrixUserID: "@assistant:matrix.local",
	}

	allowed := []AuthzRequest{
		{Action: ActionGet, ResourceKind: "status"},
		{Action: ActionList, ResourceKind: "team"},
		{Action: ActionGet, ResourceKind: "team"},
		{Action: ActionList, ResourceKind: "worker"},
		{Action: ActionGet, ResourceKind: "worker"},
		{Action: ActionList, ResourceKind: "project"},
		{Action: ActionGet, ResourceKind: "project"},
		{Action: ActionGet, ResourceKind: "project-meta"},
		{Action: ActionGet, ResourceKind: "task-meta"},
		{Action: ActionList, ResourceKind: "mcp-server"},
		{Action: ActionList, ResourceKind: "skills"},
		{Action: ActionGet, ResourceKind: "coding-runs"},
		{Action: ActionGet, ResourceKind: "task", ResourceTeam: "alpha"},
		{Action: ActionList, ResourceKind: "task"},
		{Action: ActionCreate, ResourceKind: "task", ResourceTeam: "alpha"},
		{Action: ActionUpdate, ResourceKind: "task", ResourceTeam: "alpha"},
	}
	for _, req := range allowed {
		if err := az.Authorize(caller, req); err != nil {
			t.Errorf("external agent should be allowed %s/%s (team=%q): %v", req.Action, req.ResourceKind, req.ResourceTeam, err)
		}
	}

	denied := []AuthzRequest{
		// team admin / member management
		{Action: ActionCreate, ResourceKind: "team"},
		{Action: ActionUpdate, ResourceKind: "team"},
		{Action: ActionDelete, ResourceKind: "team"},
		{Action: ActionCreate, ResourceKind: "worker"},
		{Action: ActionUpdate, ResourceKind: "worker", ResourceTeam: "alpha"},
		{Action: ActionDelete, ResourceKind: "worker"},
		{Action: ActionWorkerApproval, ResourceKind: "worker", ResourceTeam: "alpha"},
		// owner/admin actions
		{Action: ActionCreate, ResourceKind: "project"},
		{Action: ActionUpdate, ResourceKind: "project", ResourceTeam: "alpha"},
		{Action: ActionUpdate, ResourceKind: "project-meta", ResourceTeam: "alpha"},
		{Action: ActionUpdate, ResourceKind: "task-meta", ResourceTeam: "alpha"},
		{Action: ActionSTS, ResourceKind: "credentials"},
		{Action: ActionRefreshMatrixToken, ResourceKind: "credentials"},
		{Action: ActionUpdate, ResourceKind: "externalagent", ResourceName: "assistant"},
		{Action: ActionCreate, ResourceKind: "externalagent"},
		{Action: ActionUpdate, ResourceKind: "human", ResourceName: "alice"},
		{Action: ActionUpdate, ResourceKind: "manager", ResourceName: "default"},
		{Action: ActionUpdate, ResourceKind: "gateway"},
		{Action: ActionSkillPublish, ResourceKind: "skills"},
		// approvals / high-risk
		{Action: ActionTaskApprove, ResourceKind: "task", ResourceTeam: "alpha"},
		{Action: ActionDelete, ResourceKind: "task", ResourceTeam: "alpha"},
		{Action: ActionGet, ResourceKind: "checkpoint", ResourceTeam: "alpha"},
		{Action: ActionUpdate, ResourceKind: "checkpoint", ResourceTeam: "alpha"},
		// other teams
		{Action: ActionGet, ResourceKind: "task", ResourceTeam: "beta"},
		{Action: ActionUpdate, ResourceKind: "task", ResourceTeam: "beta"},
		// management surfaces not delegated
		{Action: ActionGet, ResourceKind: "audit"},
		{Action: ActionUpdate, ResourceKind: "runner-module"},
		{Action: ActionGet, ResourceKind: "loop"},
	}
	for _, req := range denied {
		if err := az.Authorize(caller, req); err == nil {
			t.Errorf("external agent must be denied %s/%s (team=%q)", req.Action, req.ResourceKind, req.ResourceTeam)
		}
	}
}

// TestAuthorizer_ExternalAgentNoTeamsDenied pins fail-closed behavior when
// the owner has lost every team (or delegated none): team-scoped task writes
// are denied rather than silently becoming global.
func TestAuthorizer_ExternalAgentNoTeamsDenied(t *testing.T) {
	caller := &CallerIdentity{Role: RoleExternalAgent, Username: "assistant", OwnerHuman: "alice"}
	az := NewAuthorizer()
	for _, action := range []Action{ActionGet, ActionList, ActionCreate, ActionUpdate} {
		if err := az.Authorize(caller, AuthzRequest{Action: action, ResourceKind: "task"}); err == nil {
			t.Errorf("team-less external agent must be denied task %s", action)
		}
	}
}
