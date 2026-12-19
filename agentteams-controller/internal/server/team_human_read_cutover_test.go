package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func TestTeamHumanReadCutoverForwardsToService(t *testing.T) {
	var gotPaths []string
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.Method+" "+r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"teams":[],"humans":[],"total":0}`)
	}))
	defer service.Close()

	scheme := newProjectTestScheme(t)
	k8s := fake.NewClientBuilder().WithScheme(scheme).Build()
	mw := authpkg.NewMiddleware(&internalStaticAuth{
		token: "public-token",
		id: &authpkg.CallerIdentity{
			Role: authpkg.RoleAdmin, Username: "admin", MatrixUserID: "@admin:matrix.local",
		},
	}, nil, authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{
		Client: k8s, Namespace: "default", KubeMode: "embedded", AuthMw: mw,
		InternalToken: "internal-token", ControllerName: "ctl-read-cutover",
		DefaultWorkerRuntime: "qwenpaw", DefaultModel: "m-default",
		ServiceURL: service.URL, ServiceTeamReadCutover: true, ServiceHumanReadCutover: true,
	})
	for _, path := range []string{"/api/v1/teams", "/api/v1/teams/team-a", "/api/v1/humans", "/api/v1/humans/admin"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer public-token")
		rec := httptest.NewRecorder()
		srv.Mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d body=%s", path, rec.Code, rec.Body.String())
		}
	}
	if len(gotPaths) != 4 || gotPaths[0] != "GET /api/v1/teams" || gotPaths[3] != "GET /api/v1/humans/admin" {
		t.Fatalf("service paths = %v", gotPaths)
	}
}
