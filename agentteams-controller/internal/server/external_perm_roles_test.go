package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func permTeam(name string, humans bool, roster ...string) *v1beta1.Team {
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"},
		Spec:       v1beta1.TeamSpec{TeamName: name},
	}
	if humans {
		team.Spec.Admin = &v1beta1.TeamAdminSpec{Name: "owner"}
	}
	for _, member := range roster {
		team.Spec.ExternalAgentMembers = append(team.Spec.ExternalAgentMembers, v1beta1.TeamExternalAgentRef{
			Name: member, Role: v1beta1.ExternalAgentRoleWorker,
		})
	}
	return team
}

func permCreateAgent(t *testing.T, h *ExternalAgentHandler, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.CreateExternalAgent(rec, extRequest(http.MethodPost, "/api/v1/agents", string(body)))
	return rec
}

func TestExternalAgentCreateWorkerJoinsTeamRoster(t *testing.T) {
	humanTeam := permTeam("team-humans", true, "worker-ok")
	humanMembersTeam := permTeam("team-members", false, "worker-member")
	humanMembersTeam.Spec.HumanMembers = []v1beta1.TeamMemberSpec{{Name: "owner", Role: "coordinator"}}
	emptyTeam := permTeam("team-empty", false, "worker-nohuman")
	rosterlessTeam := permTeam("team-rosterless", true)
	h, k, _, _ := newExternalAgentTestKit(t, nil, humanTeam, humanMembersTeam, emptyTeam, rosterlessTeam)

	if rec := permCreateAgent(t, h, map[string]any{
		"name": "worker-nohuman", "role": "worker", "team": "team-empty",
	}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "human admin or humanMembers") {
		t.Fatalf("worker in team without humans status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Creating a worker joins the Team: its name is added to the
	// authoritative externalAgentMembers roster.
	for _, tc := range []struct{ name, team string }{
		{"worker-notlisted", "team-humans"},
		{"worker-x", "team-rosterless"},
	} {
		if rec := permCreateAgent(t, h, map[string]any{
			"name": tc.name, "role": "worker", "team": tc.team,
		}); rec.Code != http.StatusCreated {
			t.Fatalf("worker %s in %s status=%d body=%s", tc.name, tc.team, rec.Code, rec.Body.String())
		}
		var team v1beta1.Team
		if err := k.Get(context.Background(), client.ObjectKey{Name: tc.team, Namespace: "ns"}, &team); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, ref := range team.Spec.ExternalAgentMembers {
			if ref.Name == tc.name {
				found = true
			}
		}
		if !found {
			t.Fatalf("worker %s not added to team %s roster: %+v", tc.name, tc.team, team.Spec.ExternalAgentMembers)
		}
	}
	// ownerHuman is optional for a worker; it is not a permission source.
	rec := permCreateAgent(t, h, map[string]any{
		"name": "worker-ok", "role": "worker", "team": "team-humans",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid worker without ownerHuman status=%d body=%s", rec.Code, rec.Body.String())
	}
	out := extDecode(t, rec)
	if out["role"] != v1beta1.ExternalAgentRoleWorker || out["ownerHuman"] != "" || out["team"] != "team-humans" {
		t.Fatalf("worker response = %v", out)
	}
	// team admin=human anchor is sufficient as well.
	if rec := permCreateAgent(t, h, map[string]any{
		"name": "worker-member", "role": "worker", "team": "team-members",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("valid worker in humanMembers team status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func permAssignmentAgent(name, role, team, owner string) *v1beta1.ExternalAgent {
	return &v1beta1.ExternalAgent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1beta1.ExternalAgentSpec{
			Name: name, Type: v1beta1.ExternalAgentTypeExternal,
			Role: role, Team: team, OwnerHuman: owner,
		},
		Status: v1beta1.ExternalAgentStatus{
			Status: v1beta1.ExternalAgentStatusBound, MatrixUserID: "@" + name + ":test",
			BindingTokenHash: "deadbeef", BindingExpiresAt: "2099-01-01T00:00:00Z",
		},
	}
}

func TestExternalAgentAssignmentRulesByRole(t *testing.T) {
	owner := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{Username: "alice", PermissionLevel: 2, AccessibleTeams: []string{"alpha"}},
	}
	alpha := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			TeamName:             "alpha",
			Admin:                &v1beta1.TeamAdminSpec{Name: "alice"},
			ExternalAgentMembers: []v1beta1.TeamExternalAgentRef{{Name: "worker-a", Role: v1beta1.ExternalAgentRoleWorker}},
		},
	}
	beta := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "beta", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			TeamName: "beta",
			Admin:    &v1beta1.TeamAdminSpec{Name: "bob"},
			ExternalAgentMembers: []v1beta1.TeamExternalAgentRef{
				{Name: "worker-b", Role: v1beta1.ExternalAgentRoleWorker},
			},
		},
	}
	workerA := permAssignmentAgent("worker-a", v1beta1.ExternalAgentRoleWorker, "alpha", "")
	workerB := permAssignmentAgent("worker-b", v1beta1.ExternalAgentRoleWorker, "beta", "alice")
	assistant := permAssignmentAgent("assistant", v1beta1.ExternalAgentRoleAssistant, "", "alice")
	k := externalAssignmentClient(t, owner, alpha, beta, workerA, workerB, assistant)

	leaderA := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-a", Team: "alpha"}
	leaderB := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-b", Team: "beta"}
	ownerAlice := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha"}}

	if !externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), leaderA, "alpha", workerA) {
		t.Fatal("worker's own team leader must be able to assign it")
	}
	if externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), leaderB, "beta", workerA) {
		t.Fatal("another team's leader must not assign the worker")
	}
	if externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), ownerAlice, "alpha", workerA) {
		t.Fatal("ownerHuman must not grant assignment authority over a worker")
	}
	if !externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), leaderB, "beta", workerB) {
		t.Fatal("worker-b belongs to beta and must be assignable by its leader")
	}
	if externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), ownerAlice, "alpha", workerB) {
		t.Fatal("worker-b's ownerHuman (alice) must not grant assignment authority")
	}
	// The assistant keeps owner + owner-team-leader assignment.
	if !externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), ownerAlice, "alpha", assistant) {
		t.Fatal("owner must be able to assign its assistant")
	}
	if !externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), leaderA, "alpha", assistant) {
		t.Fatal("owner-team leader must be able to assign the assistant")
	}
	if externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), leaderB, "beta", assistant) {
		t.Fatal("non-owner-team leader must not assign the assistant")
	}

	// A worker dropped from the authoritative roster loses assignment
	// eligibility even though spec.team still names the team.
	alphaNoRoster := alpha.DeepCopy()
	alphaNoRoster.Spec.ExternalAgentMembers = nil
	k2 := externalAssignmentClient(t, owner, alphaNoRoster, workerA)
	if externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k2, "default"), leaderA, "alpha", workerA) {
		t.Fatal("worker outside the Team roster must not be assignable")
	}
	// A worker in a Team without a human anchor is rejected.
	alphaNoHuman := alpha.DeepCopy()
	alphaNoHuman.Spec.Admin = nil
	k3 := externalAssignmentClient(t, owner, alphaNoHuman, workerA)
	if externalAgentAssignableBy(context.Background(), authpkg.NewCRExternalAgentLookup(k3, "default"), leaderA, "alpha", workerA) {
		t.Fatal("worker in a team without humans must not be assignable")
	}
}

func TestExternalAgentsForTeamByRole(t *testing.T) {
	owner := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{Username: "alice", PermissionLevel: 2, AccessibleTeams: []string{"alpha"}},
	}
	alpha := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			TeamName: "alpha", Admin: &v1beta1.TeamAdminSpec{Name: "alice"},
			ExternalAgentMembers: []v1beta1.TeamExternalAgentRef{
				{Name: "worker-a", Role: v1beta1.ExternalAgentRoleWorker},
				{Name: "worker-stale", Role: v1beta1.ExternalAgentRoleWorker},
			},
		},
	}
	beta := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "beta", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			TeamName: "beta", Admin: &v1beta1.TeamAdminSpec{Name: "bob"},
			ExternalAgentMembers: []v1beta1.TeamExternalAgentRef{
				{Name: "worker-b", Role: v1beta1.ExternalAgentRoleWorker},
			},
		},
	}
	assistant := permAssignmentAgent("assistant", v1beta1.ExternalAgentRoleAssistant, "", "alice")
	workerA := permAssignmentAgent("worker-a", v1beta1.ExternalAgentRoleWorker, "alpha", "")
	workerB := permAssignmentAgent("worker-b", v1beta1.ExternalAgentRoleWorker, "beta", "alice")
	workerStale := permAssignmentAgent("worker-stale", v1beta1.ExternalAgentRoleWorker, "beta", "")
	k := externalAssignmentClient(t, owner, alpha, beta, assistant, workerA, workerB, workerStale)

	alphaAgents, err := externalAgentsForTeam(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	names := func(agents []v1beta1.ExternalAgent) map[string]bool {
		out := map[string]bool{}
		for _, agent := range agents {
			out[agent.Name] = true
		}
		return out
	}
	gotAlpha := names(alphaAgents)
	if !gotAlpha["assistant"] || !gotAlpha["worker-a"] || len(gotAlpha) != 2 {
		t.Fatalf("alpha roster = %v, want assistant + worker-a", gotAlpha)
	}
	betaAgents, err := externalAgentsForTeam(context.Background(), authpkg.NewCRExternalAgentLookup(k, "default"), "beta")
	if err != nil {
		t.Fatal(err)
	}
	gotBeta := names(betaAgents)
	if !gotBeta["worker-b"] || len(gotBeta) != 1 {
		t.Fatalf("beta roster = %v, want only worker-b", gotBeta)
	}
}
