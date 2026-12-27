package controller

import (
	"context"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func externalTeamFixture() (*v1beta1.Human, *v1beta1.ExternalAgent, *v1beta1.Worker, *v1beta1.Team) {
	owner := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{DisplayName: "Owner", Username: "owner", PermissionLevel: 2, AccessibleTeams: []string{"team-a"}},
	}
	agent := &v1beta1.ExternalAgent{
		ObjectMeta: metav1.ObjectMeta{Name: "assist", Namespace: "default"},
		Spec: v1beta1.ExternalAgentSpec{
			Name:         "assist",
			Type:         v1beta1.ExternalAgentTypeExternal,
			Team:         "team-a",
			Role:         v1beta1.ExternalAgentRoleAssistant,
			OwnerHuman:   "owner",
			MatrixHandle: "assist",
		},
		Status: v1beta1.ExternalAgentStatus{
			Status:           v1beta1.ExternalAgentStatusBound,
			MatrixUserID:     "@assist:matrix.local",
			BindingTokenHash: "deadbeef",
			BindingExpiresAt: "2099-01-01T00:00:00Z",
		},
	}
	leader := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "lead", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Runtime: "copaw", Model: "qwen"},
		Status: v1beta1.WorkerStatus{
			SpecHash:     "leader-hash",
			Phase:        "Running",
			MatrixUserID: "@lead:matrix.local",
			RoomID:       "!room-lead:matrix.local",
		},
	}
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "lead", Role: "team_leader"}},
			ExternalAgentMembers: []v1beta1.TeamExternalAgentRef{
				{Name: "assist", Role: v1beta1.ExternalAgentRoleAssistant},
			},
		},
	}
	return owner, agent, leader, team
}

func TestReconcileTeam_ExternalAgentMemberLifecycle(t *testing.T) {
	ctx := context.Background()
	owner, agent, leader, team := externalTeamFixture()
	rig := newTeamReconcileRig(t, owner, agent, leader, team)

	patchBase := client.MergeFrom(team.DeepCopy())
	team.Status.Phase = "Pending"
	if err := rig.client.Status().Patch(ctx, team, patchBase); err != nil {
		t.Fatalf("init team status: %v", err)
	}
	patchBase = client.MergeFrom(team.DeepCopy())
	if _, err := rig.r.reconcileTeam(ctx, team, patchBase); err != nil {
		t.Fatalf("reconcile bound external member: %v", err)
	}

	var got v1beta1.Team
	if err := rig.client.Get(ctx, types.NamespacedName{Name: "team-a", Namespace: "default"}, &got); err != nil {
		t.Fatalf("get team: %v", err)
	}
	if got.Status.Phase != "Active" {
		t.Fatalf("phase = %q, want Active", got.Status.Phase)
	}
	ms := got.Status.MemberByName("assist")
	if ms == nil {
		t.Fatal("external member status missing")
	}
	if ms.Kind != "external" || ms.Role != v1beta1.ExternalAgentRoleAssistant || ms.OwnerHuman != "owner" ||
		ms.BindingStatus != v1beta1.ExternalAgentStatusBound || ms.MatrixUserID != "@assist:matrix.local" ||
		!ms.Observed || !ms.Ready || ms.Phase != "Running" {
		t.Fatalf("external member status = %+v", ms)
	}
	if got.Status.ReadyWorkers != 0 || got.Status.TotalWorkers != 0 {
		t.Fatalf("external member must not count as a container worker: ready=%d total=%d", got.Status.ReadyWorkers, got.Status.TotalWorkers)
	}

	invited := false
	for _, call := range rig.provisioner.Calls.InviteToRoom {
		if call.RoomID == "!team-team-a:localhost" && call.UserID == "@assist:matrix.local" {
			invited = true
		}
	}
	if !invited {
		t.Fatalf("external member was not invited to team room: %+v", rig.provisioner.Calls.InviteToRoom)
	}

	leaderRuntime, ok := runtimeConfigCallFor(rig.deployer.Calls.DeployMemberRuntimeConfig, "lead")
	if !ok {
		t.Fatal("leader runtime config call missing")
	}
	rosterFound := false
	for _, member := range leaderRuntime.TeamMembers {
		if member.Name == "assist" && member.Kind == "external" && member.Role == v1beta1.ExternalAgentRoleAssistant &&
			member.OwnerHuman == "owner" && member.MatrixUserID == "@assist:matrix.local" {
			rosterFound = true
		}
	}
	if !rosterFound {
		t.Fatalf("runtime roster missing external member: %+v", leaderRuntime.TeamMembers)
	}

	// Unbind the agent: the next Team reconcile must remove it from the Team
	// room and reflect the non-bound state in Team.status.members.
	var updatedAgent v1beta1.ExternalAgent
	if err := rig.client.Get(ctx, types.NamespacedName{Name: "assist", Namespace: "default"}, &updatedAgent); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	updatedAgent.Status.Status = v1beta1.ExternalAgentStatusUnbound
	updatedAgent.Status.BindingTokenHash = ""
	if err := rig.client.Update(ctx, &updatedAgent); err != nil {
		t.Fatalf("unbind agent: %v", err)
	}
	if err := rig.client.Get(ctx, types.NamespacedName{Name: "team-a", Namespace: "default"}, &got); err != nil {
		t.Fatalf("get team before unbind reconcile: %v", err)
	}
	patchBase = client.MergeFrom(got.DeepCopy())
	if _, err := rig.r.reconcileTeam(ctx, &got, patchBase); err != nil {
		t.Fatalf("reconcile unbound external member: %v", err)
	}
	if err := rig.client.Get(ctx, types.NamespacedName{Name: "team-a", Namespace: "default"}, &got); err != nil {
		t.Fatalf("get team after unbind reconcile: %v", err)
	}
	ms = got.Status.MemberByName("assist")
	if ms == nil || ms.BindingStatus != v1beta1.ExternalAgentStatusUnbound || ms.Ready || ms.Observed {
		t.Fatalf("external member status after unbind = %+v", ms)
	}
	kicked := false
	for _, call := range rig.provisioner.Calls.KickFromRoom {
		if call.RoomID == "!team-team-a:localhost" && call.UserID == "@assist:matrix.local" {
			kicked = true
		}
	}
	if !kicked {
		t.Fatalf("external member was not kicked from team room: %+v", rig.provisioner.Calls.KickFromRoom)
	}
}

func TestResolveExternalAgentMembersValidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*v1beta1.ExternalAgent, *v1beta1.Human, *v1beta1.Team)
		substr string
	}{
		{
			name: "missing owner human",
			mutate: func(a *v1beta1.ExternalAgent, _ *v1beta1.Human, _ *v1beta1.Team) {
				a.Spec.OwnerHuman = "ghost"
			},
			substr: "owner Human",
		},
		{
			name: "worker-scoped owner",
			mutate: func(_ *v1beta1.ExternalAgent, h *v1beta1.Human, _ *v1beta1.Team) {
				h.Spec.PermissionLevel = 3
			},
			substr: "unsupported permissionLevel",
		},
		{
			name: "revoked agent",
			mutate: func(a *v1beta1.ExternalAgent, _ *v1beta1.Human, _ *v1beta1.Team) {
				a.Status.Status = v1beta1.ExternalAgentStatusRevoked
			},
			substr: "revoked",
		},
		{
			name: "duplicate ref",
			mutate: func(_ *v1beta1.ExternalAgent, _ *v1beta1.Human, team *v1beta1.Team) {
				team.Spec.ExternalAgentMembers = append(team.Spec.ExternalAgentMembers, v1beta1.TeamExternalAgentRef{Name: "assist", Role: "assistant"})
			},
			substr: "duplicate",
		},
		{
			name: "worker name collision",
			mutate: func(_ *v1beta1.ExternalAgent, _ *v1beta1.Human, team *v1beta1.Team) {
				team.Spec.WorkerMembers = append(team.Spec.WorkerMembers, v1beta1.TeamWorkerRef{Name: "assist", Role: "worker"})
			},
			substr: "collides with workerMembers",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner, agent, _, team := externalTeamFixture()
			tc.mutate(agent, owner, team)
			c := newTeamTestClient(t, owner, agent, team)
			r := &TeamReconciler{Client: c}
			if _, err := r.resolveExternalAgentMembers(context.Background(), team); err == nil || !strings.Contains(err.Error(), tc.substr) {
				t.Fatalf("err = %v, want containing %q", err, tc.substr)
			}
		})
	}
}

func TestExternalAgentToTeamRequests(t *testing.T) {
	owner, agent, _, team := externalTeamFixture()
	other := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "other-team", Namespace: "default"},
	}
	c := newTeamTestClient(t, owner, agent, team, other)
	r := &TeamReconciler{Client: c}
	reqs := r.externalAgentToTeamRequests(context.Background(), agent)
	if len(reqs) != 1 || reqs[0].Name != "team-a" || reqs[0].Namespace != "default" {
		t.Fatalf("requests = %+v, want only team-a", reqs)
	}
}

func TestReconcileTeam_OwnerDerivedExternalMemberWithoutTeamCRMembership(t *testing.T) {
	ctx := context.Background()
	owner, agent, leader, team := externalTeamFixture()
	team.Spec.ExternalAgentMembers = nil // optional roster/display list is empty
	rig := newTeamReconcileRig(t, owner, agent, leader, team)
	patchBase := client.MergeFrom(team.DeepCopy())
	team.Status.Phase = "Pending"
	if err := rig.client.Status().Patch(ctx, team, patchBase); err != nil {
		t.Fatalf("init team status: %v", err)
	}
	patchBase = client.MergeFrom(team.DeepCopy())
	if _, err := rig.r.reconcileTeam(ctx, team, patchBase); err != nil {
		t.Fatalf("reconcile owner-derived external member: %v", err)
	}
	var got v1beta1.Team
	if err := rig.client.Get(ctx, types.NamespacedName{Name: "team-a", Namespace: "default"}, &got); err != nil {
		t.Fatalf("get team: %v", err)
	}
	if ms := got.Status.MemberByName("assist"); ms == nil || ms.Kind != "external" || ms.OwnerHuman != "owner" {
		t.Fatalf("owner-derived external member missing from status: %+v", got.Status.Members)
	}
	invited := false
	for _, call := range rig.provisioner.Calls.InviteToRoom {
		if call.RoomID == "!team-team-a:localhost" && call.UserID == "@assist:matrix.local" {
			invited = true
		}
	}
	if !invited {
		t.Fatalf("owner-derived external member was not invited to team room: %+v", rig.provisioner.Calls.InviteToRoom)
	}
	// Removing the owner from the team revokes room/roster eligibility even
	// though Team.spec.externalAgentMembers never listed the agent.
	var updatedOwner v1beta1.Human
	if err := rig.client.Get(ctx, types.NamespacedName{Name: "owner", Namespace: "default"}, &updatedOwner); err != nil {
		t.Fatal(err)
	}
	updatedOwner.Spec.AccessibleTeams = nil
	if err := rig.client.Update(ctx, &updatedOwner); err != nil {
		t.Fatal(err)
	}
	if err := rig.client.Get(ctx, types.NamespacedName{Name: "team-a", Namespace: "default"}, &got); err != nil {
		t.Fatal(err)
	}
	patchBase = client.MergeFrom(got.DeepCopy())
	if _, err := rig.r.reconcileTeam(ctx, &got, patchBase); err != nil {
		t.Fatalf("reconcile after owner loses team: %v", err)
	}
	if err := rig.client.Get(ctx, types.NamespacedName{Name: "team-a", Namespace: "default"}, &got); err != nil {
		t.Fatal(err)
	}
	if ms := got.Status.MemberByName("assist"); ms != nil {
		t.Fatalf("external member remained after owner lost team: %+v", ms)
	}
	kicked := false
	for _, call := range rig.provisioner.Calls.KickFromRoom {
		if call.RoomID == "!team-team-a:localhost" && call.UserID == "@assist:matrix.local" {
			kicked = true
		}
	}
	if !kicked {
		t.Fatalf("external member was not kicked after owner lost team: %+v", rig.provisioner.Calls.KickFromRoom)
	}
}

// unorderedExternalAgentClient simulates a cache whose List order is not
// stable, as the controller-runtime cache provides no ordering guarantee.
type unorderedExternalAgentClient struct {
	client.Client
}

func (c *unorderedExternalAgentClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if agents, ok := list.(*v1beta1.ExternalAgentList); ok {
		for i, j := 0, len(agents.Items)-1; i < j; i, j = i+1, j-1 {
			agents.Items[i], agents.Items[j] = agents.Items[j], agents.Items[i]
		}
	}
	return nil
}

// TestResolveExternalAgentMembersOwnerDerivedOrder verifies that owner-derived
// assistants keep a deterministic roster order. The roster is rendered into
// MemberRuntimeConfig; an unstable order would change the config content on
// every Team reconcile and trigger a Worker reload.
func TestResolveExternalAgentMembersOwnerDerivedOrder(t *testing.T) {
	ctx := context.Background()
	owner, _, _, team := externalTeamFixture()
	team.Spec.WorkerMembers = nil
	team.Spec.ExternalAgentMembers = nil
	objs := []client.Object{owner}
	for _, name := range []string{"zeta", "alpha", "mid"} {
		objs = append(objs, &v1beta1.ExternalAgent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: v1beta1.ExternalAgentSpec{
				Name:         name,
				Type:         v1beta1.ExternalAgentTypeExternal,
				Team:         "team-a",
				Role:         v1beta1.ExternalAgentRoleAssistant,
				OwnerHuman:   "owner",
				MatrixHandle: name,
			},
			Status: v1beta1.ExternalAgentStatus{
				Status:       v1beta1.ExternalAgentStatusBound,
				MatrixUserID: "@" + name + ":matrix.local",
			},
		})
	}
	base := newTeamTestClient(t, objs...)
	for _, tc := range []struct {
		name   string
		client client.Client
	}{
		{"cache order", base},
		{"reverse cache order", &unorderedExternalAgentClient{Client: base}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &TeamReconciler{Client: tc.client}
			got, err := r.resolveExternalAgentMembers(ctx, team)
			if err != nil {
				t.Fatalf("resolveExternalAgentMembers: %v", err)
			}
			names := make([]string, 0, len(got))
			for _, member := range got {
				names = append(names, member.ref.Name)
			}
			want := []string{"alpha", "mid", "zeta"}
			if strings.Join(names, ",") != strings.Join(want, ",") {
				t.Fatalf("owner-derived order = %v, want %v", names, want)
			}
		})
	}
}
