package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/credentials"
)

func TestAdminPasswordHandlerRequiresAdminBeforeAnyOperation(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req := httptest.NewRequest(method, "/api/v1/admin/password", nil)
		req = req.WithContext(context.WithValue(req.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{Role: auth.RoleManager}))
		res := httptest.NewRecorder()
		adminPasswordHandler(&credentials.AdminPasswordRotation{}, "admin", method).ServeHTTP(res, req)
		if res.Code != http.StatusForbidden || res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s status=%d headers=%v", method, res.Code, res.Header())
		}
	}
}

func TestAdminPasswordHandlerRejectsInvalidInputBeforeRotation(t *testing.T) {
	const invalidBody = `{"currentPassword":"old-password","newPassword":"new-password","username":"someone-else"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/password", strings.NewReader(invalidBody))
	req = req.WithContext(context.WithValue(req.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{Role: auth.RoleAdmin}))
	res := httptest.NewRecorder()
	adminPasswordHandler(&credentials.AdminPasswordRotation{}, "admin", http.MethodPost).ServeHTTP(res, req)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("status=%d", res.Code)
	}
}
