package server

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/credentialapproval"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/pkg/envproxy"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestCredentialApprovalRoutes(t *testing.T) {
	k := fake.NewClientBuilder().WithScheme(newTaskTestScheme(t)).Build()
	registry := backend.NewRegistry([]backend.WorkerBackend{backend.NewDockerBackend(backend.DockerConfig{}, ""), newTestApprovalBackend()})
	for _, tc := range []struct {
		mode, role, id string
		want           int
	}{
		{"embedded", auth.RoleAdmin, "@operator:test", 200},
		{"embedded", auth.RoleAdmin, "", 403},
		{"embedded", auth.RoleManager, "", 403},
		{"embedded", auth.RoleWorker, "", 403},
		{"incluster", auth.RoleAdmin, "@operator:test", 200},
		{"incluster", auth.RoleWorker, "", 403},
	} {
		identity := &auth.CallerIdentity{Role: tc.role, MatrixUserID: tc.id}
		mw := auth.NewMiddleware(&roleAuthenticator{identity: identity}, nil, auth.NewAuthorizer(), k, "default")
		server := NewHTTPServer(":0", ServerDeps{KubeMode: tc.mode, Client: k, Namespace: "default", Backend: registry, AuthMw: mw, DataDir: t.TempDir()})
		req := httptest.NewRequest("GET", credentialapproval.API, nil)
		req.Header.Set("Authorization", "Bearer test-identity")
		rec := httptest.NewRecorder()
		server.Mux.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("list %s/%s: %d", tc.mode, tc.role, rec.Code)
		}
		if tc.mode == "embedded" || tc.mode == "incluster" {
			req = httptest.NewRequest("POST", envproxy.CheckPath, strings.NewReader("{}"))
			rec = httptest.NewRecorder()
			server.Mux.ServeHTTP(rec, req)
			if rec.Code != 403 {
				t.Fatalf("invalid proof returned %d", rec.Code)
			}
		}
	}
}

func newTestApprovalBackend() *backend.K8sBackend {
	return backend.NewK8sBackendWithClient(nil, backend.K8sConfig{Namespace: "default"}, "", nil)
}
