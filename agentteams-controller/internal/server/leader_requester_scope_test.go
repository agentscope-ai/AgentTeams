package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// leaderScopedRequesterFixture builds the same Leader-intake fixture as
// leaderIntakeInRoom, but the Team Admin stays @human:test while the source
// message is authored by requester. L1/scoped/outsider Human CRs are added
// so the requester policy can be exercised without changing the Team Admin.
func leaderScopedRequesterFixture(t *testing.T, room, requester string) *ProjectHandler {
	t.Helper()
	h, store := taskCreateFixture(t)
	h.oss = &mcLikeOSS{Memory: store}
	var team v1.Team
	if err := h.client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "alpha"}, &team); err != nil {
		t.Fatal(err)
	}
	team.Spec.Admin = &v1.TeamAdminSpec{Name: "human", MatrixUserID: "@human:test"}
	team.Status.TeamRoomID = "!team:test"
	team.Status.AssistantRecipient = service.TeamAssistantRecipient("@human:test", "")
	if err := h.client.Update(t.Context(), &team); err != nil {
		t.Fatal(err)
	}
	for _, human := range []*v1.Human{
		{ObjectMeta: metav1.ObjectMeta{Name: "human", Namespace: "default"}, Status: v1.HumanStatus{MatrixUserID: "@human:test"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "l1", Namespace: "default"}, Spec: v1.HumanSpec{PermissionLevel: 1}, Status: v1.HumanStatus{MatrixUserID: "@l1:test"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "scoped", Namespace: "default"}, Spec: v1.HumanSpec{PermissionLevel: 2, AccessibleTeams: []string{"alpha"}}, Status: v1.HumanStatus{MatrixUserID: "@scoped:test"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "outsider", Namespace: "default"}, Spec: v1.HumanSpec{PermissionLevel: 2, AccessibleTeams: []string{"other"}}, Status: v1.HumanStatus{MatrixUserID: "@outsider:test"}},
	} {
		if err := h.client.Create(t.Context(), human); err != nil {
			t.Fatal(err)
		}
	}
	// The source event and the newer-input frontier scan both come from the
	// requester's messages; bind them to the requester under test.
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer leader-intake-token" {
			t.Errorf("source read used another actor's credential")
		}
		if strings.HasSuffix(r.URL.Path, "/messages") {
			_ = json.NewEncoder(w).Encode(map[string]any{"chunk": []any{map[string]any{
				"event_id": "$confirmation", "sender": requester, "type": "m.room.message",
				"content": map[string]any{"msgtype": "m.text", "body": "Confirm analysis and a Draft PR"},
			}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"event_id": "$confirmation", "room_id": room, "sender": requester,
			"type": "m.room.message", "content": map[string]any{"msgtype": "m.text", "body": "Confirm analysis and a Draft PR"},
		})
	}))
	t.Cleanup(source.Close)
	creds := &service.FileCredentialStore{Dir: t.TempDir()}
	if err := creds.Save(t.Context(), "lead-cr", &service.WorkerCredentials{MatrixToken: "leader-intake-token"}); err != nil {
		t.Fatal(err)
	}
	mx := &leaderIntakeMatrix{&planTestMatrix{rooms: map[string]matrix.CreateRoomRequest{}}}
	h.coordination.deps.MatrixClient = mx
	h.coordination.deps.MatrixConfig = matrix.Config{ServerURL: source.URL}
	h.coordination.deps.Provisioner = service.NewProvisioner(service.ProvisionerConfig{Matrix: mx, Creds: creds, MatrixDomain: "test"})
	return h
}

func TestLeaderIntakeAdmitsL1AndAccessibleHumansBeyondTeamAdmin(t *testing.T) {
	for _, tc := range []struct {
		name      string
		requester string
	}{
		{"team_admin", "@human:test"},
		{"l1_without_team_scope", "@l1:test"},
		{"accessible_team", "@scoped:test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := leaderScopedRequesterFixture(t, "!leader-dm:test", tc.requester)
			w := leaderCreate(t, h, authpkg.RoleTeamLeader, "lead-cr", tc.requester, "!leader-dm:test", "lead-cr")
			if w.Code != 201 {
				t.Fatalf("Leader intake for %s: %d %s", tc.requester, w.Code, w.Body.String())
			}
		})
	}
}

func TestLeaderIntakeRejectsUnscopedHumanRequester(t *testing.T) {
	h := leaderScopedRequesterFixture(t, "!leader-dm:test", "@outsider:test")
	w := leaderCreate(t, h, authpkg.RoleTeamLeader, "lead-cr", "@outsider:test", "!leader-dm:test", "lead-cr")
	if w.Code != 403 || !strings.Contains(w.Body.String(), "task source or Leader route unavailable") {
		t.Fatalf("unscoped requester: %d %s", w.Code, w.Body.String())
	}
}
