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
