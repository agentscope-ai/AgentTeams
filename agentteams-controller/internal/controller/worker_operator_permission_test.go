package controller

import (
	"context"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestOwningTeamAdminPermissionLevel covers the Team.spec.admin.name ->
// Human.spec.permissionLevel resolution that backs the L1 approval-gate
// environment injection (AgentTeams ISSUE-6).
func TestOwningTeamAdminPermissionLevel(t *testing.T) {
	t.Parallel()

	worker := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "worker-a", Namespace: "default"}}
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			Admin:         &v1beta1.TeamAdminSpec{Name: "alice"},
			WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "worker-a", Role: "worker"}},
		},
	}
	admin := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{DisplayName: "Alice", PermissionLevel: 1},
	}
	betaTeam := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "beta", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			Admin:         &v1beta1.TeamAdminSpec{Name: "bob"},
			WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "worker-b", Role: "worker"}},
		},
	}
	bob := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "bob", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{DisplayName: "Bob", PermissionLevel: 2},
	}
	workerB := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "worker-b", Namespace: "default"}}
	noAdminTeam := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "no-admin", Namespace: "default"},
		Spec:       v1beta1.TeamSpec{WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "standalone", Role: "worker"}}},
	}
	standalone := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "standalone", Namespace: "default"}}
	ghostTeam := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "ghost-admin", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			Admin:         &v1beta1.TeamAdminSpec{Name: "ghost"},
			WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "ghost-member", Role: "worker"}},
		},
	}
	ghostMember := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "ghost-member", Namespace: "default"}}
	free := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "free", Namespace: "default"}}

	c := fake.NewClientBuilder().
		WithScheme(newWorkerScheme(t)).
		WithObjects(worker, team, admin, betaTeam, bob, workerB, noAdminTeam, standalone, ghostTeam, ghostMember, free).
		Build()
	r := &WorkerReconciler{Client: c}

	if got := r.owningTeamAdminPermissionLevel(context.Background(), worker); got != 1 {
		t.Errorf("member of team with L1 admin: got %d, want 1", got)
	}
	if got := r.owningTeamAdminPermissionLevel(context.Background(), workerB); got != 2 {
		t.Errorf("member of team with L2 admin: got %d, want 2", got)
	}
	if got := r.owningTeamAdminPermissionLevel(context.Background(), standalone); got != 0 {
		t.Errorf("member of team without admin: got %d, want 0", got)
	}
	if got := r.owningTeamAdminPermissionLevel(context.Background(), ghostMember); got != 0 {
		t.Errorf("member of team with missing admin human: got %d, want 0", got)
	}
	if got := r.owningTeamAdminPermissionLevel(context.Background(), free); got != 0 {
		t.Errorf("worker in no team: got %d, want 0", got)
	}
}

// TestL1TeamAdminWorkerApprovalGateEnv verifies the full reconcile path:
// a worker whose owning Team's admin is an L1/systemAdmin human
// (permissionLevel == 1) gets QWENPAW_OPERATOR_PERMISSION_LEVEL=1 in its
// container environment, while an L2 admin does not (AgentTeams ISSUE-6).
func TestL1TeamAdminWorkerApprovalGateEnv(t *testing.T) {
	t.Parallel()
	worker := newWorker("member", v1beta1.WorkerSpec{Runtime: "qwenpaw", Image: "worker:v1"})
	admin := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "l1-admin", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{DisplayName: "L1 Admin", PermissionLevel: 1},
	}
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			Admin:         &v1beta1.TeamAdminSpec{Name: "l1-admin"},
			WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "member", Role: "team_leader"}},
		},
	}
	rig := newWorkerRig(t, worker, team, admin)
	if _, _, err := rig.reconcile("member"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	req, ok := rig.backend.LastCreateReq()
	if !ok {
		t.Fatal("expected a runtime create request")
	}
	if got := req.Env["QWENPAW_OPERATOR_PERMISSION_LEVEL"]; got != "1" {
		t.Fatalf("QWENPAW_OPERATOR_PERMISSION_LEVEL=%q, want %q (L1 admin team)", got, "1")
	}
}

func TestL2TeamAdminWorkerApprovalGateEnvAbsent(t *testing.T) {
	t.Parallel()
	worker := newWorker("member", v1beta1.WorkerSpec{Runtime: "qwenpaw", Image: "worker:v1"})
	admin := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "l2-admin", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{DisplayName: "L2 Admin", PermissionLevel: 2},
	}
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			Admin:         &v1beta1.TeamAdminSpec{Name: "l2-admin"},
			WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "member", Role: "team_leader"}},
		},
	}
	rig := newWorkerRig(t, worker, team, admin)
	if _, _, err := rig.reconcile("member"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	req, ok := rig.backend.LastCreateReq()
	if !ok {
		t.Fatal("expected a runtime create request")
	}
	if got, present := req.Env["QWENPAW_OPERATOR_PERMISSION_LEVEL"]; present {
		t.Fatalf("QWENPAW_OPERATOR_PERMISSION_LEVEL=%q present, want absent (L2 admin team)", got)
	}
}

// TestWorkerEnvExplicitOperatorLevelWins verifies that an explicit
// spec.env declaration of QWENPAW_OPERATOR_PERMISSION_LEVEL always wins
// over the controller's L1-injected value (AgentTeams ISSUE-6).
func TestWorkerEnvExplicitOperatorLevelWins(t *testing.T) {
	t.Parallel()
	worker := newWorker("member", v1beta1.WorkerSpec{
		Runtime: "qwenpaw",
		Image:   "worker:v1",
		Env:     map[string]string{"QWENPAW_OPERATOR_PERMISSION_LEVEL": "2"},
	})
	admin := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "l1-admin", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{DisplayName: "L1 Admin", PermissionLevel: 1},
	}
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			Admin:         &v1beta1.TeamAdminSpec{Name: "l1-admin"},
			WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "member", Role: "team_leader"}},
		},
	}
	rig := newWorkerRig(t, worker, team, admin)
	if _, _, err := rig.reconcile("member"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	req, ok := rig.backend.LastCreateReq()
	if !ok {
		t.Fatal("expected a runtime create request")
	}
	if got := req.Env["QWENPAW_OPERATOR_PERMISSION_LEVEL"]; got != "2" {
		t.Fatalf("QWENPAW_OPERATOR_PERMISSION_LEVEL=%q, want %q (explicit spec.env wins)", got, "2")
	}
}
