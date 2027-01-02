package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestWorkerQwenpawPluginManageRoute pins the mux registration for the
// qwenpaw plugin uninstall and status verbs: both must reach the auth chain
// (401 without a token) instead of the mux's 404.
func TestWorkerQwenpawPluginManageRoute(t *testing.T) {
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).
		WithRuntimeObjects(&v1beta1.Worker{
			ObjectMeta: metav1.ObjectMeta{Name: "qp-worker", Namespace: "default"},
			Spec:       v1beta1.WorkerSpec{Runtime: "qwenpaw"},
		}).Build()
	auth := &pluginsRouteStaticAuth{tokens: map[string]*authpkg.CallerIdentity{
		"admin-token": {Role: authpkg.RoleAdmin, Username: "admin"},
	}}
	mw := authpkg.NewMiddleware(auth, nil, authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{
		Client:          k8s,
		Namespace:       "default",
		KubeMode:        "embedded",
		ContainerPrefix: "agentteams-worker-",
		AuthMw:          mw,
	})

	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/workers/qp-worker/plugins/qwenpaw-hub", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("DELETE uninstall route: code=%d body=%s, want 401 (route registered)", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/workers/qp-worker/plugins/qwenpaw-hub/status", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET status route: code=%d body=%s, want 401 (route registered)", rec.Code, rec.Body.String())
	}
}

// TestWorkerQwenpawPluginManageRuntimeGate pins the qwenpaw-only runtime gate:
// a non-qwenpaw worker is rejected before any upstream dial.
func TestWorkerQwenpawPluginManageRuntimeGate(t *testing.T) {
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).
		WithRuntimeObjects(&v1beta1.Worker{
			ObjectMeta: metav1.ObjectMeta{Name: "codex-worker", Namespace: "default"},
			Spec:       v1beta1.WorkerSpec{Runtime: "codex"},
		}).Build()
	auth := &pluginsRouteStaticAuth{tokens: map[string]*authpkg.CallerIdentity{
		"admin-token": {Role: authpkg.RoleAdmin, Username: "admin"},
	}}
	mw := authpkg.NewMiddleware(auth, nil, authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{
		Client:          k8s,
		Namespace:       "default",
		KubeMode:        "embedded",
		ContainerPrefix: "agentteams-worker-",
		AuthMw:          mw,
	})

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/workers/codex-worker/plugins/qwenpaw-hub", nil)
	req.Header.Set("Authorization", "Bearer admin-token")
	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("codex worker uninstall: code=%d body=%s, want 400", rec.Code, rec.Body.String())
	}
}
