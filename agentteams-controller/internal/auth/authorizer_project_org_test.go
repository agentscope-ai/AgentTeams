package auth

import "testing"

// TestAuthorizer_ProjectOrg pins the controller gate for the per-human
// workbench project organization document: admin (L1 human admin or system
// admin) and L2 human may GET/PUT, while manager, team-leader, worker,
// external agent and the worker-scoped read-only L3 human are denied.
func TestAuthorizer_ProjectOrg(t *testing.T) {
	az := NewAuthorizer()
	allowed := []*CallerIdentity{
		{Role: RoleAdmin, Username: "admin", HumanPermissionLevel: 1},
		{Role: RoleAdmin, Username: "system-admin"},
		{Role: RoleHuman, Username: "alice", HumanPermissionLevel: 2, Teams: []string{"team-a"}},
		{Role: RoleHuman, Username: "bob"},
	}
	for _, caller := range allowed {
		for _, action := range []Action{ActionGet, ActionUpdate} {
			if err := az.Authorize(caller, AuthzRequest{Action: action, ResourceKind: "project-org"}); err != nil {
				t.Errorf("%s %q should be allowed %s project-org, got: %v", caller.Role, caller.Username, action, err)
			}
		}
	}
	denied := []*CallerIdentity{
		{Role: RoleManager, Username: "manager"},
		{Role: RoleTeamLeader, Username: "lead", Team: "team-a"},
		{Role: RoleWorker, Username: "w1", WorkerName: "w1", Team: "team-a"},
		{Role: RoleHuman, Username: "viewer-l3", HumanPermissionLevel: 3, AccessibleWorkers: []string{"w1"}},
		{Role: RoleHuman, Username: "viewer-l3-short", AccessibleWorkers: []string{"w1"}},
	}
	for _, caller := range denied {
		for _, action := range []Action{ActionGet, ActionUpdate} {
			if err := az.Authorize(caller, AuthzRequest{Action: action, ResourceKind: "project-org"}); err == nil {
				t.Errorf("%s %q must be denied %s project-org", caller.Role, caller.Username, action)
			}
		}
	}
	for _, caller := range []*CallerIdentity{
		{Role: RoleAdmin, Username: "admin"},
		{Role: RoleHuman, Username: "alice"},
	} {
		for _, action := range []Action{ActionCreate, ActionDelete, ActionList} {
			if err := az.Authorize(caller, AuthzRequest{Action: action, ResourceKind: "project-org"}); err == nil {
				t.Errorf("%s %q must be denied %s project-org", caller.Role, caller.Username, action)
			}
		}
	}
}
