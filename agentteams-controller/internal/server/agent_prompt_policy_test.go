package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestLeaderPromptEditRequiresTeamFlagCurrentMembershipAndAuthorizedHuman(t *testing.T) {
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a"},
		Spec: v1beta1.TeamSpec{
			AllowLeaderPromptEdit: true,
			Admin:                 &v1beta1.TeamAdminSpec{Name: "team-admin", MatrixUserID: "@team-admin:test"},
			WorkerMembers: []v1beta1.TeamWorkerRef{
				{Name: "leader-a", Role: "team_leader"}, {Name: "worker-a", Role: "worker"},
			},
		},
	}
	leader := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "leader-a", Team: "team-a"}
	human := func(name string, level int) *v1beta1.Human {
		return &v1beta1.Human{ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:   v1beta1.HumanSpec{PermissionLevel: level},
			Status: v1beta1.HumanStatus{MatrixUserID: "@" + name + ":test"}}
	}
	admin := human("admin", 2)
	admin.Labels = map[string]string{v1beta1.LabelSystemAdmin: "true"}
	for _, tc := range []struct {
		name   string
		origin *v1beta1.Human
		allow  bool
	}{
		{"system admin", admin, true},
		{"L1", human("l1", 1), true},
		{"team admin", human("team-admin", 2), true},
		{"ordinary L2 team member", human("member", 2), false},
		{"other team admin", human("other-team-admin", 2), false},
		{"L3", human("l3", 3), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, target := range []string{"worker-a", "leader-a"} {
				if got := leaderPromptEditAllowed(team, leader, target, tc.origin, tc.origin.Status.MatrixUserID); got != tc.allow {
					t.Fatalf("%s: got %v, want %v", target, got, tc.allow)
				}
				if leaderPromptEditAllowed(team, leader, target, tc.origin, "@forged:test") {
					t.Fatalf("%s: origin identity must match the verified sender", target)
				}
			}
		})
	}
	if leaderPromptEditAllowed(team, leader, "worker-a", nil, "") {
		t.Fatal("no origin authorization must deny")
	}
	if leaderPromptEditAllowed(team, leader, "worker-b", admin, admin.Status.MatrixUserID) {
		t.Fatal("even admin-origin requests cannot grant cross-team Leader writes")
	}
	if leaderPromptEditAllowed(team, leader, "leader-a", nil, "") {
		t.Fatal("a Leader cannot change its own prompt without a verified human origin")
	}
	formerLeader := *leader
	formerLeader.Username = "old-leader"
	if leaderPromptEditAllowed(team, &formerLeader, "worker-a", admin, admin.Status.MatrixUserID) {
		t.Fatal("stale Leader role must not authorize a write")
	}
	team.Spec.AllowLeaderPromptEdit = false
	if leaderPromptEditAllowed(team, leader, "worker-a", admin, admin.Status.MatrixUserID) {
		t.Fatal("admin origin must not bypass disabled Leader delegation")
	}
	if leaderPromptEditAllowed(team, leader, "leader-a", admin, admin.Status.MatrixUserID) {
		t.Fatal("a Leader editing its own prompt still requires the Team setting")
	}
}

func TestLeaderCannotChangeTeamPromptDelegationSetting(t *testing.T) {
	az := authpkg.NewAuthorizer()
	req := authpkg.AuthzRequest{Action: authpkg.ActionUpdate, ResourceKind: "team", ResourceName: "team-a"}
	for _, role := range []string{authpkg.RoleTeamLeader, authpkg.RoleWorker, authpkg.RoleHuman} {
		if err := az.Authorize(&authpkg.CallerIdentity{Role: role, Username: "actor", Team: "team-a"}, req); err == nil {
			t.Fatalf("%s must not receive generic Team update authority", role)
		}
	}
	for _, role := range []string{authpkg.RoleAdmin, authpkg.RoleManager} {
		if err := az.Authorize(&authpkg.CallerIdentity{Role: role}, req); err != nil {
			t.Fatalf("%s should retain Team update authority: %v", role, err)
		}
	}
}

func TestTeamPromptDelegationSettingCRUD(t *testing.T) {
	const name = "demo-team"
	leader := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "leader-a", Namespace: "default"}}
	worker := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "worker-a", Namespace: "default"}}
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(leader, worker, createTeamTestAdmin()).Build()
	h := NewResourceHandler(k8s, "default", nil, "", nil)
	rec := postTeam(t, h, `{"name":"demo-team","admin":{"name":"alice"},"workerMembers":[{"name":"leader-a","role":"team_leader"},{"name":"worker-a","role":"worker"}]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	assertSetting := func(rec *httptest.ResponseRecorder, want bool) {
		t.Helper()
		var resp TeamResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.AllowLeaderPromptEdit != want {
			t.Fatalf("response flag = %v, want %v (err %v)", resp.AllowLeaderPromptEdit, want, err)
		}
		var team v1beta1.Team
		if err := k8s.Get(context.Background(), client.ObjectKey{Name: name, Namespace: "default"}, &team); err != nil || team.Spec.AllowLeaderPromptEdit != want {
			t.Fatalf("persisted flag = %v, want %v (err %v)", team.Spec.AllowLeaderPromptEdit, want, err)
		}
	}
	assertSetting(rec, false)
	for _, step := range []struct {
		body string
		want bool
	}{
		{`{"allowLeaderPromptEdit":true}`, true},
		{`{"description":"unrelated edit"}`, true},
		{`{"allowLeaderPromptEdit":false}`, false},
	} {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/teams/"+name, bytes.NewBufferString(step.body))
		req.SetPathValue("name", name)
		rec := httptest.NewRecorder()
		h.UpdateTeam(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
		}
		assertSetting(rec, step.want)
	}
}
