package auth

import "testing"

func TestAuthorizeTaskForgeMatrix(t *testing.T) {
	cases := []struct {
		name   string
		role   string
		kind   string
		action Action
		allow  bool
	}{
		{"admin task get", RoleAdmin, "task", ActionGet, true},
		{"manager task get", RoleManager, "task", ActionGet, true},
		{"manager task update", RoleManager, "task", ActionUpdate, false},
		{"human task get", RoleHuman, "task", ActionGet, true},
		{"human task create", RoleHuman, "task", ActionCreate, true},
		{"human task delete", RoleHuman, "task", ActionDelete, false},
		{"admin task delete (restore)", RoleAdmin, "task", ActionDelete, true},
		{"worker task delete (restore)", RoleWorker, "task", ActionDelete, false},
		{"leader task delete (restore)", RoleTeamLeader, "task", ActionDelete, false},
		{"leader task update", RoleTeamLeader, "task", ActionUpdate, true},
		{"worker task update", RoleWorker, "task", ActionUpdate, true},
		{"worker task list", RoleWorker, "task", ActionList, true},
		{"worker task create", RoleWorker, "task", ActionCreate, false},
		{"external task get", RoleExternalAgent, "task", ActionGet, true},
		{"external task list", RoleExternalAgent, "task", ActionList, true},
		{"external task create", RoleExternalAgent, "task", ActionCreate, true},
		{"external task update", RoleExternalAgent, "task", ActionUpdate, true},
		{"external task approve denied", RoleExternalAgent, "task", ActionTaskApprove, false},
		{"external task delete denied", RoleExternalAgent, "task", ActionDelete, false},
		{"human task approve", RoleHuman, "task", ActionTaskApprove, true},
		{"external checkpoint get denied", RoleExternalAgent, "checkpoint", ActionGet, false},
		{"human checkpoint get", RoleHuman, "checkpoint", ActionGet, true},
		{"human checkpoint create", RoleHuman, "checkpoint", ActionCreate, true},
		{"human checkpoint update", RoleHuman, "checkpoint", ActionUpdate, true},
		{"leader checkpoint update", RoleTeamLeader, "checkpoint", ActionUpdate, true},
		{"manager checkpoint update", RoleManager, "checkpoint", ActionUpdate, false},
		{"worker checkpoint update", RoleWorker, "checkpoint", ActionUpdate, false},
		{"manager loop get", RoleManager, "loop", ActionGet, true},
		{"manager loop update", RoleManager, "loop", ActionUpdate, true},
		{"manager loop create", RoleManager, "loop", ActionCreate, false},
		{"human loop get", RoleHuman, "loop", ActionGet, false},
		{"admin runner update", RoleAdmin, "runner-module", ActionUpdate, true},
		{"manager runner get", RoleManager, "runner-module", ActionGet, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caller := &CallerIdentity{Role: tc.role, Username: "u", Team: "alpha"}
			err := (&Authorizer{}).Authorize(caller, AuthzRequest{Action: tc.action, ResourceKind: tc.kind, ResourceTeam: "alpha"})
			if (err == nil) != tc.allow {
				t.Fatalf("allow=%v err=%v", tc.allow, err)
			}
		})
	}
}
