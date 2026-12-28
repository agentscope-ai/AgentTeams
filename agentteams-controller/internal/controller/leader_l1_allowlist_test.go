package controller

import (
	"context"
	"reflect"
	"sort"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestL1HumanMatrixIDsSkipsNonL1DeletedAndUnprovisioned(t *testing.T) {
	now := metav1.Now()
	human := func(name, namespace string, level int, mxid string) *v1beta1.Human {
		return &v1beta1.Human{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec:       v1beta1.HumanSpec{PermissionLevel: level},
			Status:     v1beta1.HumanStatus{MatrixUserID: mxid},
		}
	}
	deleting := human("deleted", "default", 1, "@deleted:external")
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{finalizerName}
	c := newTeamTestClient(t,
		human("root", "default", 1, "@root:external"),
		human("root2", "default", 1, "@root2:external"),
		human("pending", "default", 1, ""),
		human("l2", "default", 2, "@l2:external"),
		human("l3", "default", 3, "@l3:external"),
		human("other", "elsewhere", 1, "@other:external"),
		deleting,
	)
	ids, err := l1HumanMatrixIDs(context.Background(), c, "default")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"@root:external", "@root2:external"}
	sort.Strings(want)
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("l1HumanMatrixIDs=%v, want %v", ids, want)
	}
}

func leaderDMAllowPolicyFixture() (*v1beta1.Team, []teamWorkerMember, teamWorkerMember, teamWorkerMember) {
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			Admin: &v1beta1.TeamAdminSpec{Name: "admin", MatrixUserID: "@team-admin:matrix.local"},
			HumanMembers: []v1beta1.TeamMemberSpec{
				{Name: "coord", MatrixUserID: "@coord:matrix.local", Role: "coordinator"},
			},
		},
	}
	leader := teamWorkerMember{
		ref:            v1beta1.TeamWorkerRef{Name: "lead", Role: "team_leader"},
		runtimeName:    "lead",
		humanMatrixIDs: []string{"@accessible:matrix.local"},
	}
	worker := teamWorkerMember{ref: v1beta1.TeamWorkerRef{Name: "dev"}, runtimeName: "dev"}
	return team, []teamWorkerMember{leader, worker}, leader, worker
}

func TestTeamChannelPolicyAddsAllL1HumansToLeaderDMonly(t *testing.T) {
	r := &TeamReconciler{}
	team, members, leader, worker := leaderDMAllowPolicyFixture()
	l1IDs := []string{"@l1:matrix.local"}

	leaderPolicy := r.teamChannelPolicy(team, members, "lead", leader, RoleTeamLeader, l1IDs)
	for _, want := range []string{
		"@l1:matrix.local",         // all L1 humans, even without Team access
		"@accessible:matrix.local", // current.humanMatrixIDs (accessibleWorkers)
		"@team-admin:matrix.local", // Team admin
		"@coord:matrix.local",      // coordinator humanMember
	} {
		if !stringSliceContains(leaderPolicy.DMAllowFrom, want) {
			t.Errorf("leader dmAllowFrom=%v, want %s", leaderPolicy.DMAllowFrom, want)
		}
	}
	if stringSliceContains(leaderPolicy.GroupAllowFrom, "@l1:matrix.local") {
		t.Errorf("leader groupAllowFrom=%v, the L1 rule must stay DM-only", leaderPolicy.GroupAllowFrom)
	}

	workerPolicy := r.teamChannelPolicy(team, members, "lead", worker, RoleTeamWorker, l1IDs)
	if stringSliceContains(workerPolicy.DMAllowFrom, "@l1:matrix.local") ||
		stringSliceContains(workerPolicy.GroupAllowFrom, "@l1:matrix.local") {
		t.Errorf("worker policy=%+v, the all-L1 Leader DM rule must not apply to workers", workerPolicy)
	}
}

func TestTeamChannelPolicyLeaderL1HumanRespectsExplicitDMDeny(t *testing.T) {
	r := &TeamReconciler{}
	team, members, leader, _ := leaderDMAllowPolicyFixture()
	team.Spec.ChannelPolicy = &v1beta1.ChannelPolicySpec{DmDenyExtra: []string{"@l1:matrix.local"}}
	policy := r.teamChannelPolicy(team, members, "lead", leader, RoleTeamLeader,
		[]string{"@l1:matrix.local", "@l1-other:matrix.local"})
	if stringSliceContains(policy.DMAllowFrom, "@l1:matrix.local") {
		t.Errorf("leader dmAllowFrom=%v, explicit DmDenyExtra must still deny L1", policy.DMAllowFrom)
	}
	if !stringSliceContains(policy.DMAllowFrom, "@l1-other:matrix.local") {
		t.Errorf("leader dmAllowFrom=%v, non-denied L1 human must remain allowed", policy.DMAllowFrom)
	}
}
