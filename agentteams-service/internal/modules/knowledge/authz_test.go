package knowledge

import (
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

func info(kind ScopeKind, owner string) ScopeInfo {
	return ScopeInfo{ID: MakeScope(kind, owner), Kind: kind, Owner: owner}
}

func TestPolicyCanReadMatrix(t *testing.T) {
	admin := &identity.Identity{Role: identity.RoleAdmin, Username: "admin"}
	manager := &identity.Identity{Role: identity.RoleManager, Username: "manager", Team: "alpha"}
	l2Alpha := &identity.Identity{
		Role: identity.RoleHuman, HumanPermissionLevel: 2,
		Username: "h1", MatrixUserID: "@h1:test", Teams: []string{"alpha"},
	}
	l2None := &identity.Identity{Role: identity.RoleHuman, HumanPermissionLevel: 2, Username: "h9", MatrixUserID: "@h9:test"}
	l3 := &identity.Identity{
		Role: identity.RoleHuman, HumanPermissionLevel: 3,
		Username: "h3", AccessibleWorkers: []string{"w1"},
	}
	leader := &identity.Identity{Role: identity.RoleTeamLeader, Username: "leader", Team: "alpha", WorkerName: "leader"}
	worker := &identity.Identity{Role: identity.RoleWorker, Username: "w1", WorkerName: "w1", Team: "alpha"}

	teamAlpha := info(ScopeTeam, "alpha")
	teamBeta := info(ScopeTeam, "beta")
	humanH1 := info(ScopeHuman, "h1")
	humanH2 := info(ScopeHuman, "h2")
	agentW1 := ScopeInfo{ID: "agent:w1", Kind: ScopeAgent, Owner: "w1", Team: "alpha"}
	agentW2 := ScopeInfo{ID: "agent:w2", Kind: ScopeAgent, Owner: "w2", Team: "beta"}
	projectAlpha := ScopeInfo{ID: "project:p1", Kind: ScopeProject, Owner: "p1", Teams: []string{"alpha"}}
	projectBeta := ScopeInfo{ID: "project:p2", Kind: ScopeProject, Owner: "p2", Teams: []string{"beta"}}

	cases := []struct {
		name   string
		caller *identity.Identity
		scope  ScopeInfo
		want   bool
	}{
		{name: "admin everything human", caller: admin, scope: humanH2, want: true},
		{name: "admin everything team", caller: admin, scope: teamBeta, want: true},
		{name: "admin everything agent", caller: admin, scope: agentW2, want: true},
		{name: "manager everything project", caller: manager, scope: projectBeta, want: true},

		{name: "l2 own human", caller: l2Alpha, scope: humanH1, want: true},
		{name: "l2 other human denied", caller: l2Alpha, scope: humanH2, want: false},
		{name: "l2 own team", caller: l2Alpha, scope: teamAlpha, want: true},
		{name: "l2 other team denied", caller: l2Alpha, scope: teamBeta, want: false},
		{name: "l2 participating project", caller: l2Alpha, scope: projectAlpha, want: true},
		{name: "l2 other project denied", caller: l2Alpha, scope: projectBeta, want: false},
		{name: "l2 agent private denied", caller: l2Alpha, scope: agentW1, want: false},
		{name: "l2 no teams human scope of self still readable", caller: l2None, scope: humanH2, want: false},

		{name: "l3 assigned agent readable", caller: l3, scope: agentW1, want: true},
		{name: "l3 other agent denied", caller: l3, scope: agentW2, want: false},
		{name: "l3 team denied", caller: l3, scope: teamAlpha, want: false},
		{name: "l3 human denied", caller: l3, scope: humanH1, want: false},

		{name: "leader own team", caller: leader, scope: teamAlpha, want: true},
		{name: "leader other team denied", caller: leader, scope: teamBeta, want: false},
		{name: "leader team project", caller: leader, scope: projectAlpha, want: true},
		{name: "leader other project denied", caller: leader, scope: projectBeta, want: false},
		{name: "leader team agent ops read", caller: leader, scope: agentW1, want: true},
		{name: "leader other agent denied", caller: leader, scope: agentW2, want: false},
		{name: "leader human denied", caller: leader, scope: humanH1, want: false},

		{name: "worker own agent", caller: worker, scope: agentW1, want: true},
		{name: "worker other agent denied", caller: worker, scope: agentW2, want: false},
		{name: "worker team denied", caller: worker, scope: teamAlpha, want: false},
		{name: "worker human denied", caller: worker, scope: humanH1, want: false},

		{name: "anonymous denied", caller: nil, scope: teamAlpha, want: false},
	}
	policy := Policy{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := policy.CanRead(tc.caller, tc.scope); got != tc.want {
				t.Fatalf("CanRead(%+v, %s) = %v, want %v", tc.caller, tc.scope.ID, got, tc.want)
			}
		})
	}
}

func TestPolicyCanReindex(t *testing.T) {
	cases := []struct {
		name   string
		caller *identity.Identity
		want   bool
	}{
		{name: "admin", caller: &identity.Identity{Role: identity.RoleAdmin}, want: true},
		{name: "manager", caller: &identity.Identity{Role: identity.RoleManager}, want: true},
		{name: "l2 human", caller: &identity.Identity{Role: identity.RoleHuman, HumanPermissionLevel: 2}, want: false},
		{name: "team leader", caller: &identity.Identity{Role: identity.RoleTeamLeader}, want: false},
		{name: "worker", caller: &identity.Identity{Role: identity.RoleWorker}, want: false},
		{name: "anonymous", caller: nil, want: false},
	}
	policy := Policy{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := policy.CanReindex(tc.caller); got != tc.want {
				t.Fatalf("CanReindex(%+v) = %v, want %v", tc.caller, got, tc.want)
			}
		})
	}
}

func TestParseScope(t *testing.T) {
	cases := []struct {
		id    string
		kind  ScopeKind
		owner string
		ok    bool
	}{
		{id: "human:h1", kind: ScopeHuman, owner: "h1", ok: true},
		{id: "team:alpha", kind: ScopeTeam, owner: "alpha", ok: true},
		{id: "agent:w1", kind: ScopeAgent, owner: "w1", ok: true},
		{id: "project:p1", kind: ScopeProject, owner: "p1", ok: true},
		{id: "bogus", ok: false},
		{id: "bogus:x", ok: false},
		{id: "team:", ok: false},
		{id: ":alpha", ok: false},
		{id: "team:a/b", ok: false},
		{id: "team:a b", ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			kind, owner, ok := ParseScope(tc.id)
			if ok != tc.ok || kind != tc.kind || owner != tc.owner {
				t.Fatalf("ParseScope(%q) = (%q,%q,%v), want (%q,%q,%v)", tc.id, kind, owner, ok, tc.kind, tc.owner, tc.ok)
			}
		})
	}
	if got := MakeScope(ScopeTeam, "alpha"); got != "team:alpha" {
		t.Fatalf("MakeScope = %q", got)
	}
}

func TestPolicyExternalAssistantOwnerAnchors(t *testing.T) {
	ext := &identity.Identity{
		Role: identity.RoleExternalAgent, Username: "e2e-secretary-qp002",
		OwnerHuman: "h1", Teams: []string{"alpha"},
	}
	cases := []struct {
		name  string
		scope ScopeInfo
		want  bool
	}{
		{"owner human scope read", info(ScopeHuman, "h1"), true},
		{"other human scope denied", info(ScopeHuman, "h2"), false},
		{"owner team scope read", info(ScopeTeam, "alpha"), true},
		{"other team scope denied", info(ScopeTeam, "beta"), false},
		{"owner project scope read", ScopeInfo{ID: "project:p1", Kind: ScopeProject, Owner: "p1", Teams: []string{"alpha"}}, true},
		{"other project scope denied", ScopeInfo{ID: "project:p2", Kind: ScopeProject, Owner: "p2", Teams: []string{"beta"}}, false},
		{"agent scope denied", ScopeInfo{ID: "agent:w1", Kind: ScopeAgent, Owner: "w1", Team: "alpha"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := (Policy{}).CanRead(ext, tc.scope); got != tc.want {
				t.Fatalf("CanRead(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
	if (Policy{}).CanReindex(ext) {
		t.Fatal("external assistant must not reindex")
	}
	worker := &identity.Identity{Role: identity.RoleExternalAgent, Username: "e2e-worker-1217", Teams: []string{"alpha"}}
	if (Policy{}).CanRead(worker, info(ScopeTeam, "alpha")) {
		t.Fatal("external worker without owner must not read owner anchors")
	}
}
