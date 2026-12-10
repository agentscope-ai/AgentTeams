package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
)

type managerMCPGateway struct {
	gateway.Client
	requests int
}

func (g *managerMCPGateway) ManageManagerMCP(_ context.Context, _, _ string, _ url.Values, body json.RawMessage) (json.RawMessage, int, error) {
	g.requests++
	return body, http.StatusOK, nil
}

func TestManagerMCPRequiresManagerIdentity(t *testing.T) {
	backend := &managerMCPGateway{}
	h := managerMCP(ServerDeps{Gateway: backend})
	for _, role := range []string{auth.RoleWorker, auth.RoleTeamLeader, auth.RoleManager} {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/gateway/manager-mcp/mcpServer", strings.NewReader(`{"name":"fixture"}`))
		req = req.WithContext(context.WithValue(req.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{Role: role}))
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		want := http.StatusForbidden
		if role == auth.RoleManager {
			want = http.StatusOK
		}
		if res.Code != want {
			t.Fatalf("role %s: got %d, want %d", role, res.Code, want)
		}
	}
	if backend.requests != 1 {
		t.Fatalf("forwarded %d requests, want one", backend.requests)
	}
}

func TestManagerProjectAdminJoinUsesControllerIdentity(t *testing.T) {
	joins := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/members"):
			if req.Header.Get("Authorization") != "Bearer manager-token" {
				t.Error("membership was read without the Manager identity")
			}
			_, _ = w.Write([]byte(`{"chunk":[{"state_key":"@admin:test","content":{"membership":"invite"}}]}`))
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/join"):
			if req.Header.Get("Authorization") != "Bearer controller-admin-token" {
				t.Error("administrator join did not use the Controller identity")
			}
			joins++
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	cfg := matrix.Config{ServerURL: server.URL, Domain: "test", AdminUser: "admin"}
	h := joinProjectAdmin(ServerDeps{MatrixClient: matrix.NewTuwunelClient(cfg, nil), MatrixConfig: cfg}, &TaskRoomArchiveHandler{
		actorToken: func(context.Context, *http.Request, *auth.CallerIdentity) (string, error) {
			return "manager-token", nil
		},
		adminToken: func(context.Context) (string, error) { return "controller-admin-token", nil },
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/rooms/!project:test/join-admin", nil)
	req = req.WithContext(context.WithValue(req.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{Role: auth.RoleManager}))
	req.SetPathValue("roomId", "!project:test")
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != http.StatusNoContent || joins != 1 || res.Body.Len() != 0 {
		t.Fatalf("project admin join: HTTP %d, joins=%d", res.Code, joins)
	}
}
