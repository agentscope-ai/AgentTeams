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
}
