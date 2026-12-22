package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
	t.Run("default-runtime", func(t *testing.T) { testTopicLifecycle(t, "") })
	for _, runtime := range []string{"codex", "hermes", "deepseek-harness", "openhuman", "claudecode", "qwenpaw"} {
		t.Run(runtime, func(t *testing.T) { testTopicLifecycle(t, runtime) })
	}
}
func testTopicLifecycle(t *testing.T, runtime string) {
	coord, agent, _ := assistantFixture(t, runtime)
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

	call(alice, "PATCH", archive, 200)
	var gone atomic.Bool
	var failOnce atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_synapse/admin/v1/rooms/!private:test" {
			w.WriteHeader(400)
			return
		}
		if r.Method == "DELETE" {
			gone.Store(true)
			return
		}
		if gone.Load() {
			if !failOnce.Swap(true) {
				w.WriteHeader(503)
				return
			}
			w.WriteHeader(404)
			io.WriteString(w, `{"errcode":"M_NOT_FOUND"}`)
			return
		}
		io.WriteString(w, `{"room_id":"!private:test"}`)
	}))
	defer srv.Close()
	h.deps.MatrixConfig.ServerURL = srv.URL
	attempts := 0
	h.topicTransport = topicTransportFunc(func(r *http.Request) (*http.Response, error) {
		attempts++
		if r.Method != "POST" || r.URL.Path != "/api/v1/chat/context/purge" || gone.Load() {
			t.Fatal("invalid purge request")
		}
		code := 200
		if attempts == 1 {
			code = 409
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(`{"purged":true}`))}, nil
	})
	deleteRequest(alice, 503)
	if gone.Load() {
		t.Fatal("busy session lost its room")
	}
	deleteRequest(alice, 502)
	deleteRequest(alice, 200)
	deleteRequest(alice, 200)
	if !gone.Load() || attempts != 2 || strings.Contains(call(alice, "GET", "", 200), "abcdefghijklmnop") {
		t.Fatal("delete did not converge")
	}
	call(alice, "POST", body, 409)
}

type topicTransportFunc func(*http.Request) (*http.Response, error)

func (f topicTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func (m *topicMatrix) ControllerAdminToken(context.Context) (string, error)    { return "admin", nil }
func (m *topicMatrix) GetRoomState(_ context.Context, room, typ, key, token string) (map[string]any, error) {
	return m.requests[0].InitialState[0].Content, nil
}
