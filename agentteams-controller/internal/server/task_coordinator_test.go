package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func coordinatorHuman(name string) v1.Human {
	var human v1.Human
	human.Name, human.Namespace = name, "default"
	human.Status.MatrixUserID = "@" + name + ":test"
	human.Spec.PermissionLevel = 2
	return human
}

func TestCoordinatorAudience(t *testing.T) {
	var team v1.Team
	team.Spec.Admin = &v1.TeamAdminSpec{Name: "alice"}
	bob := coordinatorHuman("bob")
	bob.Spec.AccessibleTeams = []string{"alpha"}
	humans := []v1.Human{bob, coordinatorHuman("alice")}
	for _, role := range []string{"", "member", "Coordinator", " coordinator "} {
		team.Spec.HumanMembers = []v1.TeamMemberSpec{{Name: "bob", Role: role}}
		if currentAudience(&team, humans, "@bob:test").owner != "" {
			t.Fatalf("implicit grant for %q", role)
		}
	}
	team.Spec.HumanMembers[0].Role = "coordinator"
	check := func(want ...string) {
		t.Helper()
		a := currentAudience(&team, humans, "@bob:test")
		if !slices.Equal(a.recipients(), want) || a.allows("@bob:test", "alice") {
			t.Fatalf("got %v want %v", a.recipients(), want)
		}
	}
	check("@bob:test", "@alice:test")
	team.Spec.HumanMembers[0].MatrixUserID = "@other:test"
	check("@alice:test")
	team.Spec.HumanMembers = nil
	check("@alice:test")
	team.Spec.Admin = nil
	check()
	team.Spec.HumanMembers = []v1.TeamMemberSpec{{Name: "bob", Role: "coordinator"}}
	check("@bob:test")
	team.Spec.Admin = &v1.TeamAdminSpec{Name: "bob"}
	check("@bob:test")
	humans[0].Spec.PermissionLevel = 3
	check()
	humans[0] = bob
	humans = append(humans, bob)
	check()
}

func TestCoordinatorLeaderSourceAndReadScope(t *testing.T) {
	ctx := t.Context()
	h := leaderIntakeInRoom(t, "!team:test")
	var team v1.Team
	if err := h.client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "alpha"}, &team); err != nil {
		t.Fatal(err)
	}
	team.Spec.Admin = &v1.TeamAdminSpec{Name: "alice", MatrixUserID: "@alice:test"}
	team.Spec.HumanMembers = []v1.TeamMemberSpec{{Name: "human", Role: "coordinator"}, {Name: "other", Role: "coordinator"}}
	if err := h.client.Update(ctx, &team); err != nil {
		t.Fatal(err)
	}
	var human v1.Human
	if err := h.client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "human"}, &human); err != nil {
		t.Fatal(err)
	}
	human.Spec.PermissionLevel = 2
	if err := h.client.Update(ctx, &human); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alice", "other"} {
		person := coordinatorHuman(name)
		if err := h.client.Create(ctx, &person); err != nil {
			t.Fatal(err)
		}
	}
	create := func(user, room string) *httptest.ResponseRecorder {
		return leaderCreate(t, h, authpkg.RoleTeamLeader, "lead-cr", user, room, "lead-cr")
	}
	if create("@human:test", "!leader-dm:test").Code != 403 || create("@human:test", "!other:test").Code != 403 ||
		create("@other:test", "!team:test").Code != 403 {
		t.Fatal("private room, foreign room or forged sender accepted")
	}
	w := create("@human:test", "!team:test")
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var result struct{ Task taskResource }
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	key := "teams/alpha/shared/tasks/" + result.Task.ID + "/meta.json"
	main, err := h.coordination.read(ctx, key)
	if err != nil || !coordinatorTask(main) || taskRoomRequester(main) != "@human:test" || main["assigned_to"] != "@lead:test" {
		t.Fatal("wrong requester, origin or assigned Leader")
	}
	read := func(name string) int {
		caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: name, MatrixUserID: "@" + name + ":test", Teams: []string{"alpha"}}
		r := httptest.NewRequest("GET", "/", nil)
		r.SetPathValue("id", result.Task.ID)
		rec := httptest.NewRecorder()
		h.GetTaskMeta(rec, withCaller(r, caller))
		return rec.Code
	}
	if read("human") != 200 || read("other") != 404 || read("alice") != 200 {
		t.Fatal("owner, admin or unrelated coordinator access")
	}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "human", MatrixUserID: "@human:test"}
	if h.humanRecordAccess(ctx, caller, key, "alpha", true) {
		t.Fatal("requester received write access")
	}
	formerAdmin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "other", MatrixUserID: "@other:test"}
	if !taskHumanCaller(formerAdmin) || h.humanRecordAccess(ctx, formerAdmin, key, "alpha", false) {
		t.Fatal("unrelated Matrix administrator can read shared task")
	}
	team.Spec.HumanMembers = nil
	if err := h.client.Update(ctx, &team); err != nil {
		t.Fatal(err)
	}
	if read("human") != 404 || read("alice") != 200 {
		t.Fatal("independent revocation failed")
	}
	// Replace the Leader before the first room sweep. The replacement has
	// neither the old room's power nor a Matrix account in this fixture.
	team.Spec.WorkerMembers = []v1.TeamWorkerRef{{Name: "replacement", Role: "team_leader"}}
	if err := h.client.Update(ctx, &team); err != nil {
		t.Fatal(err)
	}
	if read("alice") != 200 || read("human") != 404 || read("other") != 404 {
		t.Fatal("Leader rotation changed access to an existing team task")
	}
	mx := &revocationMatrix{leaderIntakeMatrix: h.coordination.deps.MatrixClient.(*leaderIntakeMatrix)}
	h.coordination.deps.MatrixClient = mx
	team.Status.TeamRoomID = "!replacement:test"
	if err := h.client.Update(ctx, &team); err != nil {
		t.Fatal(err)
	}
	if read("alice") != 404 {
		t.Fatal("accepted mismatched source room")
	}
	h.coordination.syncCoordinatorRoom(ctx, main)
	team.Status.TeamRoomID = "!team:test"
	if err := h.client.Update(ctx, &team); err != nil {
		t.Fatal(err)
	}
	mx.foreignRoom = true
	h.coordination.syncCoordinatorRoom(ctx, main)
	if mx.attempts != 0 {
		t.Fatal("attempted cleanup with mismatched team or task room")
	}
	mx.foreignRoom = false
	mx.failKick = true
	h.coordination.syncCoordinatorRoom(ctx, main)
	if mx.attempts != 1 || len(mx.removed) != 0 {
		t.Fatal("missing failed cleanup attempt")
	}
	mx.failKick = false
	h.coordination.syncCoordinatorRoom(ctx, main)
	if !slices.Equal(mx.removed, []string{"@human:test"}) {
		t.Fatalf("removed %v", mx.removed)
	}
}

type revocationMatrix struct {
	*leaderIntakeMatrix
	removed  []string
	attempts int
	failKick bool
}

func (m *revocationMatrix) KickFromRoomWithToken(_ context.Context, _, id, _, _ string) error {
	m.attempts++
	if m.failKick {
		return errors.New("temporary kick failure")
	}
	m.removed = append(m.removed, id)
	return nil
}

func TestCoordinatorMessagingAloneCannotCreateOrApprove(t *testing.T) {
	for _, source := range []string{"access-only", "blank-role"} {
		t.Run(source, func(t *testing.T) {
			ctx := t.Context()
			h := leaderIntakeInRoom(t, "!team:test")
			var team v1.Team
			var human v1.Human
			if err := h.client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "alpha"}, &team); err != nil {
				t.Fatal(err)
			}
			if err := h.client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "human"}, &human); err != nil {
				t.Fatal(err)
			}
			team.Spec.Admin = &v1.TeamAdminSpec{Name: "alice", MatrixUserID: "@alice:test"}
			team.Spec.HumanMembers = nil
			human.Spec.PermissionLevel = 2
			human.Spec.AccessibleTeams = nil
			if source == "access-only" {
				human.Spec.AccessibleTeams = []string{"alpha"}
			} else {
				team.Spec.HumanMembers = []v1.TeamMemberSpec{{Name: "human"}}
			}
			if err := h.client.Update(ctx, &team); err != nil {
				t.Fatal(err)
			}
			if err := h.client.Update(ctx, &human); err != nil {
				t.Fatal(err)
			}
			if w := leaderCreate(t, h, authpkg.RoleTeamLeader, "lead-cr", "@human:test", "!team:test", "lead-cr"); w.Code != 403 {
				t.Fatalf("create status %d", w.Code)
			}
			if currentAudience(&team, []v1.Human{human, coordinatorHuman("alice")}, "@human:test").allows("@human:test", "human") {
				t.Fatal("messaging user eligible to approve")
			}
		})
	}
}
