package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestTaskForgeGatewayRouteRegistration(t *testing.T) {
	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		gotPath = r.URL.Path
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer upstream.Close()
	client, err := taskforge.NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	gw := taskforge.NewGateway(client)

	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	mw := authpkg.NewMiddleware(&alwaysAdminAuth{}, authpkg.NewCREnricher(k8s, "default"), authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{Client: k8s, Namespace: "default", AuthMw: mw, TaskForgeGateway: gw})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/t1/timeline", nil)
	req.Header.Set("Authorization", "Bearer sa-token")
	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("gateway route = %d %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/internal/v1/tasks/t1/timeline" {
		t.Fatalf("upstream path = %q", gotPath)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/taskforge/tasks?project_uid=p1", nil)
	req.Header.Set("Authorization", "Bearer sa-token")
	rec = httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotPath != "/internal/v1/tasks" {
		t.Fatalf("task list route = %d path=%q", rec.Code, gotPath)
	}
}

func TestTaskForgeGatewayModelCatalogRoute(t *testing.T) {
	var gotPath, gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{"templates": []any{}, "entries": []any{}})
	}))
	defer upstream.Close()
	client, err := taskforge.NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	mw := authpkg.NewMiddleware(&alwaysAdminAuth{}, authpkg.NewCREnricher(k8s, "default"), authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{
		Client:           k8s,
		Namespace:        "default",
		AuthMw:           mw,
		TaskForgeGateway: taskforge.NewGateway(client),
	})
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/model-catalog?provider=higress&model=qwen3.8-max&templateId=qwen%2Fqwen3.8-max", nil)
	req.Header.Set("Authorization", "Bearer sa-token")
	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("model catalog route = %d %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/internal/v1/model-catalog" {
		t.Fatalf("upstream path = %q", gotPath)
	}
	uq, err := url.ParseQuery(gotQuery)
	if err != nil {
		t.Fatalf("upstream query %q: %v", gotQuery, err)
	}
	if uq.Get("provider") != "higress" || uq.Get("model") != "qwen3.8-max" ||
		uq.Get("templateId") != "qwen/qwen3.8-max" {
		t.Fatalf("upstream query = %q", gotQuery)
	}
}

func TestTaskForgeTaskListCutover(t *testing.T) {
	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		gotPath = r.URL.Path
		_ = json.NewEncoder(w).Encode(map[string]any{"tasks": []any{}})
	}))
	defer upstream.Close()
	client, err := taskforge.NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	mw := authpkg.NewMiddleware(&alwaysAdminAuth{}, authpkg.NewCREnricher(k8s, "default"), authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{Client: k8s, Namespace: "default", AuthMw: mw,
		TaskForgeGateway: taskforge.NewGateway(client), TaskForgeTaskListCutover: true})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks?project_uid=p1", nil)
	req.Header.Set("Authorization", "Bearer sa-token")
	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotPath != "/internal/v1/tasks" {
		t.Fatalf("cutover list = %d path=%q", rec.Code, gotPath)
	}
}

func TestTaskForgeGatewayClosedByDefault(t *testing.T) {
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	mw := authpkg.NewMiddleware(&alwaysAdminAuth{}, authpkg.NewCREnricher(k8s, "default"), authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{Client: k8s, Namespace: "default", AuthMw: mw})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/t1/timeline", nil)
	req.Header.Set("Authorization", "Bearer sa-token")
	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("closed gateway = %d, want 404", rec.Code)
	}
}

func TestTaskForgeTaskListCutoverOffKeepsLegacy(t *testing.T) {
	var gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		gotPath = r.URL.Path
		_ = json.NewEncoder(w).Encode(map[string]any{"tasks": []any{}})
	}))
	defer upstream.Close()
	client, err := taskforge.NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	mw := authpkg.NewMiddleware(&alwaysAdminAuth{}, authpkg.NewCREnricher(k8s, "default"), authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{Client: k8s, Namespace: "default", OSS: &mcLikeOSS{Memory: ossfake.NewMemory()}, AuthMw: mw,
		TaskForgeGateway: taskforge.NewGateway(client), TaskForgeTaskListCutover: false})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks?project_uid=p1", nil)
	req.Header.Set("Authorization", "Bearer sa-token")
	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, req)
	if gotPath != "" {
		t.Fatalf("cutover off still proxied to TaskForge: %q", gotPath)
	}
	if rec.Code == http.StatusNotFound {
		t.Fatal("legacy task list route missing when cutover is off")
	}
}

func TestTaskForgeClaimsDerivation(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks", nil)
	req.Header.Set("X-Request-Id", "req-1")
	req.Header.Set("X-Trace-Id", "trace-1")
	cases := []struct {
		name      string
		caller    *authpkg.CallerIdentity
		wantType  taskforge.ActorType
		wantID    string
		wantTeam  string
		wantHuman bool
	}{
		{"admin", &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}, taskforge.ActorSystem, "admin", "", false},
		{"manager", &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "manager"}, taskforge.ActorManager, "manager", "", false},
		{"leader", &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead", Team: "team-a"}, taskforge.ActorLeader, "lead", "team-a", false},
		{"worker", &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "w1", WorkerName: "w1", Team: "team-a"}, taskforge.ActorWorker, "w1", "team-a", false},
		{"worker username fallback", &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "u1"}, taskforge.ActorWorker, "u1", "", false},
		{"human matrix fallback", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, MatrixUserID: "@h:matrix"}, taskforge.ActorHuman, "@h:matrix", "", false},
		{"L2 single-team human scoped", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "l2", Teams: []string{"team-a"}}, taskforge.ActorHuman, "l2", "team-a", false},
		{"L2 multi-team human scoped", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "l2m", Teams: []string{"team-a", "team-b"}}, taskforge.ActorHuman, "l2m", "team-a,team-b", false},
		{"L2 pre-filled Team wins", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "l2x", Team: "explicit", Teams: []string{"other"}}, taskforge.ActorHuman, "l2x", "explicit", false},
		// Privileged-human attestation (X-Atf-Human: 1) is L1-only: the
		// service-side memory actor policy treats it as L1-equivalent
		// (every anchor). L2 (level 2) / L3 (level 3) humans must NOT
		// carry it: HumanPermissionLevel > 0 previously granted L2 full
		// anchor access including cross-human writes.
		{"L1 human admin attested", &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "h1", HumanPermissionLevel: 1}, taskforge.ActorSystem, "h1", "", true},
		{"L2 human NOT attested", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "l2t", HumanPermissionLevel: 2, Teams: []string{"deepteam"}}, taskforge.ActorHuman, "l2t", "deepteam", false},
		{"L3 human NOT attested", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "l3t", HumanPermissionLevel: 3, AccessibleWorkers: []string{"w9"}}, taskforge.ActorHuman, "l3t", "", false},
		{"external single-team assistant", &authpkg.CallerIdentity{Role: authpkg.RoleExternalAgent, Username: "assistant", Teams: []string{"team-a"}, OwnerHuman: "alice", OnBehalfOf: "alice"}, taskforge.ActorExternal, "assistant", "team-a", false},
		{"external multi-team assistant unscoped", &authpkg.CallerIdentity{Role: authpkg.RoleExternalAgent, Username: "assistant", Teams: []string{"team-a", "team-b"}, OwnerHuman: "alice", OnBehalfOf: "alice"}, taskforge.ActorExternal, "assistant", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := taskForgeClaims(tc.caller, req, "agentteams-service")
			if got.ActorType != tc.wantType || got.ActorID != tc.wantID || got.TeamID != tc.wantTeam {
				t.Fatalf("claims = %+v, want type=%s id=%q team=%q", got, tc.wantType, tc.wantID, tc.wantTeam)
			}
			if got.Human != tc.wantHuman {
				t.Fatalf("claims.Human = %v, want %v (privileged-human attestation is L1-only)", got.Human, tc.wantHuman)
			}
			if got.Audience != "agentteams-service" {
				t.Fatalf("audience = %q", got.Audience)
			}
			if got.RequestID != "req-1" || got.TraceID != "trace-1" {
				t.Fatalf("request/trace = %q/%q", got.RequestID, got.TraceID)
			}
			if got.OnBehalfOf != tc.caller.OnBehalfOf {
				t.Fatalf("on_behalf_of = %q, want %q", got.OnBehalfOf, tc.caller.OnBehalfOf)
			}
			if tc.caller.Role == authpkg.RoleExternalAgent && got.Human {
				t.Fatalf("external assistant claims must not carry Human=true")
			}
			if tc.caller.Role == authpkg.RoleExternalAgent {
				if len(got.Teams) != len(tc.caller.Teams) {
					t.Fatalf("external claims Teams = %v, want %v", got.Teams, tc.caller.Teams)
				}
				for i := range got.Teams {
					if got.Teams[i] != tc.caller.Teams[i] {
						t.Fatalf("external claims Teams = %v, want %v", got.Teams, tc.caller.Teams)
					}
				}
			} else if len(got.Teams) != 0 {
				t.Fatalf("non-external claims must not carry Teams: %v", got.Teams)
			}
		})
	}
}

// TestTaskForgeGatewayProjectArtifactsRoute pins the external
// GET /api/v1/projects/{id}/artifacts route on a routes-cutover stack: the
// controller registers the project Get gate and forwards to the service
// project aggregate with the paging query intact.
func TestTaskForgeGatewayProjectArtifactsRoute(t *testing.T) {
	var gotPath, gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{"project_id": "p1", "artifacts": []any{}})
	}))
	defer upstream.Close()
	client, err := taskforge.NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	mw := authpkg.NewMiddleware(&alwaysAdminAuth{}, authpkg.NewCREnricher(k8s, "default"), authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{
		Client: k8s, Namespace: "default", AuthMw: mw,
		TaskForgeGateway:       taskforge.NewGateway(client),
		TaskForgeRoutesCutover: true,
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/artifacts?limit=2&offset=2", nil)
	req.Header.Set("Authorization", "Bearer sa-token")
	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("project artifacts route = %d %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/internal/v1/projects/p1/artifacts" {
		t.Fatalf("upstream path = %q", gotPath)
	}
	uq, err := url.ParseQuery(gotQuery)
	if err != nil {
		t.Fatalf("upstream query %q: %v", gotQuery, err)
	}
	if uq.Get("limit") != "2" || uq.Get("offset") != "2" {
		t.Fatalf("upstream query = %q, want limit=2&offset=2", gotQuery)
	}
}
