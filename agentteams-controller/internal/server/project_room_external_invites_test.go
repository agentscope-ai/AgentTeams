package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestProjectRoomInviteSyncInvitesExternalAgentsByRoleScope(t *testing.T) {
	alice := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{Username: "alice", PermissionLevel: 2, AccessibleTeams: []string{"team-a"}},
	}
	bob := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "bob", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{Username: "bob", PermissionLevel: 2, AccessibleTeams: []string{"team-b"}},
	}
	teamA := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			TeamName: "team-a", Admin: &v1beta1.TeamAdminSpec{Name: "alice"},
			ExternalAgentMembers: []v1beta1.TeamExternalAgentRef{
				{Name: "worker-a", Role: v1beta1.ExternalAgentRoleWorker},
			},
		},
	}
	teamB := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-b", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			TeamName: "team-b", Admin: &v1beta1.TeamAdminSpec{Name: "bob"},
			ExternalAgentMembers: []v1beta1.TeamExternalAgentRef{
				{Name: "worker-b", Role: v1beta1.ExternalAgentRoleWorker},
			},
		},
	}
	sec := permAssignmentAgent("sec", v1beta1.ExternalAgentRoleAssistant, "", "alice")
	secB := permAssignmentAgent("sec-b", v1beta1.ExternalAgentRoleAssistant, "", "bob")
	workerA := permAssignmentAgent("worker-a", v1beta1.ExternalAgentRoleWorker, "team-a", "")
	workerB := permAssignmentAgent("worker-b", v1beta1.ExternalAgentRoleWorker, "team-b", "alice")
	workerNotInRoster := permAssignmentAgent("worker-c", v1beta1.ExternalAgentRoleWorker, "team-a", "")
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).
		WithObjects(alice, bob, teamA, teamB, sec, secB, workerA, workerB, workerNotInRoster).Build()

	access := map[string]any{
		"rooms": []map[string]any{
			{"room_id": "!room-1:mtx", "project_uid": "p1", "members": []string{"alice"}, "teams": []string{"team-a"}},
			{"room_id": "!room-2:mtx", "project_uid": "p2", "members": []string{"worker-b"}, "teams": []string{}},
			{"room_id": "!room-3:mtx", "project_uid": "p3", "members": []string{"bob"}, "teams": []string{"team-b"}},
			{"room_id": "!room-4:mtx", "project_uid": "p4", "members": []string{"sec-b"}, "teams": []string{}},
		},
	}
	accessBody, err := json.Marshal(access)
	if err != nil {
		t.Fatal(err)
	}
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case projectRoomInvitesPath:
			_, _ = w.Write([]byte(`{"invites":[]}`))
		case projectRoomAccessPath:
			_, _ = w.Write(accessBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer svc.Close()

	matrixClient := newInviteSyncTestMatrix()
	syncer := NewProjectRoomInviteSyncerWithAgents(k8s, "default", matrixClient, svc.URL, "internal-token")
	if err := syncer.SyncOnce(context.Background()); err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	_, sequence := matrixClient.snapshot()
	got := map[string]bool{}
	for _, call := range sequence {
		got[call.roomID+"|"+call.matrixUserID] = true
	}
	want := map[string]bool{
		"!room-1:mtx|@sec:test":      true,
		"!room-1:mtx|@worker-a:test": true,
		"!room-2:mtx|@worker-b:test": true,
		"!room-3:mtx|@worker-b:test": true,
		"!room-3:mtx|@sec-b:test":    true,
		"!room-4:mtx|@sec-b:test":    true,
	}
	if len(got) != len(want) {
		t.Fatalf("external invites = %v, want %v", got, want)
	}
	for key := range want {
		if !got[key] {
			t.Fatalf("missing invite %s in %v", key, got)
		}
	}
	for _, bad := range []string{
		"!room-1:mtx|@worker-b:test", // worker never inherits owner's project access
		"!room-1:mtx|@worker-c:test", // worker not in authoritative Team roster
		"!room-1:mtx|@sec-b:test",    // owner bob has no grant on room-1
		"!room-2:mtx|@sec:test",      // sec has no grant on room-2
	} {
		if got[bad] {
			t.Fatalf("unexpected external invite %s", bad)
		}
	}
}
