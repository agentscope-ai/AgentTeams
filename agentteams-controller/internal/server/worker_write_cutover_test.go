package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func TestWorkerWriteCutoverForwardsAdminToService(t *testing.T) {
	var gotPath, gotMethod, gotAuth string
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAuth = r.Method, r.URL.RequestURI(), r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"w1","phase":"Pending","containerManaged":true}`)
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
		InternalToken: "internal-token", ControllerName: "ctl-worker-write",
		DefaultWorkerRuntime: "qwenpaw", DefaultModel: "m-default",
		ServiceURL: service.URL, ServiceWorkerWriteCutover: true,
	})
	req := httptest.NewRequest(http.MethodPut, "/api/v1/workers/w1", nil)
	req.Header.Set("Authorization", "Bearer public-token")
	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotMethod != http.MethodPut ||
		gotPath != "/api/v1/workers/w1" || gotAuth != "Bearer public-token" {
		t.Fatalf("cutover response=%d service=%s %s auth=%q body=%s", rec.Code, gotMethod, gotPath, gotAuth, rec.Body.String())
	}
}
