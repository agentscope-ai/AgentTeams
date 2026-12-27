package controller

import (
	"context"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func workerTeamFixture(teamName string, humans bool, roster bool, workerTeam string) (*v1beta1.Team, *v1beta1.ExternalAgent) {
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: teamName, Namespace: "default"},
		Spec:       v1beta1.TeamSpec{TeamName: teamName},
	}
	if humans {
		team.Spec.Admin = &v1beta1.TeamAdminSpec{Name: "owner"}
	}
	if roster {
		team.Spec.ExternalAgentMembers = []v1beta1.TeamExternalAgentRef{
			{Name: "worker-a", Role: v1beta1.ExternalAgentRoleWorker},
		}
	}
	worker := &v1beta1.ExternalAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-a", Namespace: "default"},
		Spec: v1beta1.ExternalAgentSpec{
			Name: "worker-a", Type: v1beta1.ExternalAgentTypeExternal,
			Role: v1beta1.ExternalAgentRoleWorker, Team: workerTeam,
		},
		Status: v1beta1.ExternalAgentStatus{
			Status:           v1beta1.ExternalAgentStatusBound,
			MatrixUserID:     "@worker-a:matrix.local",
			BindingTokenHash: "deadbeef",
			BindingExpiresAt: "2099-01-01T00:00:00Z",
		},
	}
	return team, worker
}

func TestResolveExternalAgentMembersWorkerIsTeamAuthoritative(t *testing.T) {
	ctx := context.Background()
	team, worker := workerTeamFixture("team-a", true, true, "team-a")
	c := newTeamTestClient(t, team, worker)
	r := &TeamReconciler{Client: c}
	members, err := r.resolveExternalAgentMembers(ctx, team)
	if err != nil {
		t.Fatalf("resolve worker roster: %v", err)
	}
	if len(members) != 1 || members[0].ref.Name != "worker-a" || members[0].role != v1beta1.ExternalAgentRoleWorker || !members[0].bound {
		t.Fatalf("members = %+v, want one bound worker", members)
	}

	// A worker without a roster entry is not owner-derived: it disappears
	// from the authoritative roster even when spec.team still names the Team.
	teamNoRoster, workerNoRoster := workerTeamFixture("team-a", true, false, "team-a")
	c2 := newTeamTestClient(t, teamNoRoster, workerNoRoster)
	r2 := &TeamReconciler{Client: c2}
	members, err = r2.resolveExternalAgentMembers(ctx, teamNoRoster)
	if err != nil {
		t.Fatalf("resolve worker without roster: %v", err)
	}
	if len(members) != 0 {
		t.Fatalf("worker without roster entry must not be owner-derived: %+v", members)
	}

	// The Team must have a human anchor.
	teamNoHuman, workerNoHuman := workerTeamFixture("team-a", false, true, "team-a")
	c3 := newTeamTestClient(t, teamNoHuman, workerNoHuman)
	r3 := &TeamReconciler{Client: c3}
	members, err = r3.resolveExternalAgentMembers(ctx, teamNoHuman)
	if err != nil {
		t.Fatalf("resolve worker in team without humans: %v", err)
	}
	if len(members) != 0 {
		t.Fatalf("worker in team without humans must not be a member: %+v", members)
	}

	// The authoritative spec.team pointer must name this Team.
	teamMismatch, workerMismatch := workerTeamFixture("team-b", true, true, "team-a")
	c4 := newTeamTestClient(t, teamMismatch, workerMismatch)
	r4 := &TeamReconciler{Client: c4}
	members, err = r4.resolveExternalAgentMembers(ctx, teamMismatch)
	if err != nil {
		t.Fatalf("resolve worker with mismatched team: %v", err)
	}
	if len(members) != 0 {
		t.Fatalf("worker pointing at another team must not be a member: %+v", members)
	}
}

func TestExternalAgentToTeamRequestsWorkerUsesSpecTeam(t *testing.T) {
	owner := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{Username: "owner", PermissionLevel: 2, AccessibleTeams: []string{"team-a"}},
	}
	team, worker := workerTeamFixture("team-a", true, true, "team-a")
	other := &v1beta1.Team{ObjectMeta: metav1.ObjectMeta{Name: "other-team", Namespace: "default"}}
	c := newTeamTestClient(t, owner, team, other, worker)
	r := &TeamReconciler{Client: c}
	reqs := r.externalAgentToTeamRequests(context.Background(), worker)
	if len(reqs) != 1 || reqs[0].Name != "team-a" {
		t.Fatalf("requests = %+v, want only worker's spec.team team-a", reqs)
	}
}
