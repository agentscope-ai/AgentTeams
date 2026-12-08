package task

import "testing"

// A1 scope resolution (13/30 §3.5): six contract cases plus admin/on-behalf.

func TestEvaluateScope(t *testing.T) {
	teamTask := &Task{ID: "t1", ScopeType: ScopeTeam, TeamID: "team-a", ScopeID: "team-a", CreatorID: "h-creator"}
	agentTask := &Task{ID: "t2", ScopeType: ScopeAgent, ScopeID: "agent-x", CreatorID: "agent-x"}
	principalTask := &Task{ID: "t3", ScopeType: ScopePrincipal, ScopeID: "h-creator", CreatorID: "h-creator"}
	// DEF-AT-SCOPE-1: a row materialized by the controller R1 seam
	// (system actor, no team claim) is principal-scoped to that system
	// actor; its dispatch team (team_id) is the effective access boundary.
	sysTask := &Task{ID: "t4", ScopeType: ScopePrincipal, ScopeID: "controller-task-state", CreatorID: "controller-task-state", TeamID: "team-a"}
	cases := []struct {
		name string
		t    *Task
		c    Caller
		want Access
	}{
		{"team member", teamTask, Caller{ActorType: "worker", ActorID: "w1", TeamUID: "team-a"}, AccessWrite},
		{"team stranger", teamTask, Caller{ActorType: "worker", ActorID: "w2", TeamUID: "team-b"}, AccessNone},
		{"team creator keeps admin", teamTask, Caller{ActorType: "human", ActorID: "h-creator"}, AccessAdmin},
		{"agent self", agentTask, Caller{ActorType: "agent", ActorID: "agent-x"}, AccessAdmin},
		{"agent other", agentTask, Caller{ActorType: "agent", ActorID: "agent-y"}, AccessNone},
		{"principal creator", principalTask, Caller{ActorType: "human", ActorID: "h-creator"}, AccessAdmin},
		{"principal stranger", principalTask, Caller{ActorType: "human", ActorID: "h-other"}, AccessNone},
		{"system admin", principalTask, Caller{ActorType: "system", ActorID: "admin"}, AccessAdmin},
		{"on-behalf of creator", principalTask, Caller{ActorType: "manager", ActorID: "mgr", OnBehalfOfID: "h-creator"}, AccessAdmin},
		{"on-behalf of agent", agentTask, Caller{ActorType: "manager", ActorID: "mgr", OnBehalfOfID: "agent-x"}, AccessAdmin},
		{"system-materialized team member", sysTask, Caller{ActorType: "worker", ActorID: "w1", TeamUID: "team-a"}, AccessWrite},
		{"system-materialized team stranger", sysTask, Caller{ActorType: "worker", ActorID: "w2", TeamUID: "team-b"}, AccessNone},
		{"system-materialized no team stays closed", principalTask, Caller{ActorType: "worker", ActorID: "w1", TeamUID: "team-a"}, AccessNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EvaluateScope(tc.t, tc.c); got != tc.want {
				t.Fatalf("access = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveScopeFromClaims(t *testing.T) {
	team := &Task{Title: "x"}
	resolveScope(team, Caller{ActorType: "worker", ActorID: "w1", TeamUID: "team-a"})
	if team.ScopeType != ScopeTeam || team.TeamID != "team-a" || team.ScopeID != "team-a" {
		t.Fatalf("team = %+v", team)
	}
	agent := &Task{Title: "x"}
	resolveScope(agent, Caller{ActorType: "agent", ActorID: "agent-x"})
	if agent.ScopeType != ScopeAgent || agent.ScopeID != "agent-x" {
		t.Fatalf("agent = %+v", agent)
	}
	human := &Task{Title: "x"}
	resolveScope(human, Caller{ActorType: "human", ActorID: "h1"})
	if human.ScopeType != ScopePrincipal || human.ScopeID != "h1" {
		t.Fatalf("human = %+v", human)
	}
	behalf := &Task{Title: "x"}
	resolveScope(behalf, Caller{ActorType: "manager", ActorID: "mgr", OnBehalfOfID: "h9"})
	if behalf.ScopeType != ScopePrincipal || behalf.ScopeID != "h9" {
		t.Fatalf("behalf = %+v", behalf)
	}
	// DEF-AT-SCOPE-1: the R1 seam (system actor, no team claim) materializing
	// a row for a named team scopes it to that team.
	sealed := &Task{Title: "x", TeamID: "team-a"}
	resolveScope(sealed, Caller{ActorType: "system", ActorID: "controller-task-state"})
	if sealed.ScopeType != ScopeTeam || sealed.ScopeID != "team-a" {
		t.Fatalf("sealed = %+v", sealed)
	}
	sealedBare := &Task{Title: "x"}
	resolveScope(sealedBare, Caller{ActorType: "system", ActorID: "controller-task-state"})
	if sealedBare.ScopeType != ScopePrincipal || sealedBare.ScopeID != "controller-task-state" {
		t.Fatalf("sealedBare = %+v", sealedBare)
	}
	project := &Task{Title: "x", ProjectUID: "p1", TeamID: "team-own"}
	resolveScope(project, Caller{ActorType: "worker", ActorID: "w1", TeamUID: "team-a"})
	if project.ScopeType != ScopeTeam || project.ScopeID != "team-own" {
		t.Fatalf("project scope = %+v", project)
	}
}

func TestValidateKindAndScope(t *testing.T) {
	for _, ok := range []string{"", "main", "execution"} {
		if err := validateTaskKind(ok); err != nil {
			t.Fatalf("kind %q: %v", ok, err)
		}
	}
	if err := validateTaskKind("weird"); err == nil {
		t.Fatal("kind weird: want error")
	}
	for _, ok := range []string{"", "team", "agent", "principal"} {
		if err := validateScopeType(ok); err != nil {
			t.Fatalf("scope %q: %v", ok, err)
		}
	}
	if err := validateScopeType("project"); err == nil {
		t.Fatal("scope project: want error")
	}
}
