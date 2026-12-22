package server

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type topicMatrix struct {
	matrix.Client
	requests []matrix.CreateRoomRequest
}

func (m *topicMatrix) CreateRoom(_ context.Context, r matrix.CreateRoomRequest) (*matrix.RoomInfo, error) {
	m.requests = append(m.requests, r)
	return &matrix.RoomInfo{RoomID: "!private:test", Created: true}, nil
}

func TestAssistantTopicsOwnerAndRetry(t *testing.T) {
	coord, agent, _ := assistantFixture(t, "codex")
	creds := &service.FileCredentialStore{Dir: t.TempDir()}
	if err := creds.Save(t.Context(), "lead-cr", &service.WorkerCredentials{MatrixToken: "agent-token"}); err != nil {
		t.Fatal(err)
	}
	coord.deps.Provisioner = service.NewProvisioner(service.ProvisionerConfig{Creds: creds})
	var team v1.Team
	if err := coord.deps.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "alpha"}, &team); err != nil {
		t.Fatal(err)
	}
	team.Status.AssistantRecipient = service.TeamAssistantRecipient("@alice:test", "")
	if err := coord.deps.Client.Update(t.Context(), &team); err != nil {
		t.Fatal(err)
	}
	mx := &topicMatrix{}
	coord.deps.MatrixClient = mx
	h := NewAssistantHandler(coord.deps)
	alice := &auth.CallerIdentity{Role: auth.RoleHuman, Username: "alice", MatrixUserID: "@alice:test"}
	call := func(c *auth.CallerIdentity, method, body string, status int) string {
		t.Helper()
		w := httptest.NewRecorder()
		h.Topics(w, withCaller(httptest.NewRequest(method, "/api/v1/assistant/conversations?team=alpha", strings.NewReader(body)), c))
		if w.Code != status {
			t.Fatalf("got %d want %d: %s", w.Code, status, w.Body.String())
		}
		return w.Body.String()
	}
	call(agent, "GET", "", 403)
	call(&auth.CallerIdentity{Role: auth.RoleHuman, Username: "bob", MatrixUserID: "@bob:test"}, "GET", "", 403)
	call(alice, "POST", `{"id":"abcdefghijklmnop","mainRoomId":"!wrong:test"}`, 400)
	call(alice, "POST", `{"id":"abcdefghijklmnop","roomId":"!other:test","mainRoomId":"!assistant:test"}`, 400)
	body := `{"id":"abcdefghijklmnop","message":"版本规划。需要确认","mainRoomId":"!assistant:test"}`
	first := call(alice, "POST", body, 200)
	if call(alice, "POST", body, 200) != first || len(mx.requests) != 1 || !strings.Contains(first, "版本规划") {
		t.Fatal(first)
	}
	req := mx.requests[0]
	if !req.LockInvites || len(req.Invite) != 1 || req.Invite[0] != alice.MatrixUserID || req.PowerLevels[alice.MatrixUserID] != 0 || req.InitialState[0].Content["roomKind"] != "assistant_topic" {
		t.Fatal("invalid room permissions")
	}
	call(alice, "PATCH", `{"id":"abcdefghijklmnop","title":"新标题","mainRoomId":"!assistant:test"}`, 200)
	if !strings.Contains(call(alice, "GET", "", 200), "新标题") {
		t.Fatal("rename lost")
	}

	archive := `{"id":"abcdefghijklmnop","mainRoomId":"!assistant:test","archived":true}`
	manager := &auth.CallerIdentity{Role: auth.RoleManager, Username: "manager"}
	call(&auth.CallerIdentity{Role: auth.RoleTeamLeader, Username: "other"}, "PATCH", archive, 403)
	call(&auth.CallerIdentity{Role: auth.RoleWorker, Username: "lead-cr"}, "PATCH", archive, 403)
	call(manager, "POST", body, 403)
	call(manager, "PATCH", `{"id":"abcdefghijklmnop","title":"bad","mainRoomId":"!assistant:test"}`, 403)
	for _, actor := range []*auth.CallerIdentity{agent, manager} {
		w := httptest.NewRecorder()
		h.Topics(w, withCaller(httptest.NewRequest("GET", "/api/v1/assistant/conversations?team=alpha&view=archive", nil), actor))
		if w.Code != 200 || strings.Contains(w.Body.String(), "新标题") || !strings.Contains(w.Body.String(), "abcdefghijklmnop") {
			t.Fatal(w.Body.String())
		}
		if saved := call(actor, "PATCH", archive, 200); strings.Contains(saved, "新标题") || !strings.Contains(call(alice, "GET", "", 200), "archivedAt") {
			t.Fatal(saved)
		}
		restore := strings.Replace(archive, "true", "false", 1)
		call(actor, "PATCH", restore, 403)
		call(alice, "PATCH", restore, 200)
	}
	deleteRequest := func(actor *auth.CallerIdentity, expected int) {
		t.Helper()
		w := httptest.NewRecorder()
		h.Topics(w, withCaller(httptest.NewRequest("DELETE", "/api/v1/assistant/conversations?team=alpha&id=abcdefghijklmnop&mainRoomId=!assistant:test", nil), actor))
		if w.Code != expected {
			t.Fatalf("delete returned %d want %d", w.Code, expected)
		}
	}
	deleteRequest(manager, 403)
	deleteRequest(agent, 403)
	deleteRequest(alice, 409)
	call(alice, "POST", archive, 400)
	call(alice, "PATCH", strings.Replace(archive, "abcdefghijklmnop", "1234567890123456", 1), 404)
	call(alice, "PATCH", strings.Replace(archive, "!assistant:test", "!private:test", 1), 400)
	saved := call(alice, "PATCH", archive, 200)
	if !strings.Contains(saved, "archivedAt") || call(alice, "PATCH", archive, 200) != saved || !strings.Contains(call(alice, "GET", "", 200), "archivedAt") {
		t.Fatal("archive was not persisted idempotently")
	}
	restored := call(alice, "PATCH", strings.Replace(archive, "true", "false", 1), 200)
	if strings.Contains(restored, "archivedAt") || !strings.Contains(restored, "新标题") || !strings.Contains(restored, "!private:test") || len(mx.requests) != 1 {
		t.Fatal("restore changed the original room")
	}
}
