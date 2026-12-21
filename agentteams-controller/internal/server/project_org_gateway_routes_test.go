package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestProjectOrgGatewayAuthorizerAndClaims pins the outer /api/v1/project-org
// route: it is registered whenever the TaskForge gateway exists (independent
// of the legacy-route cutover flags), the authorizer admits admin and L2
// humans only, and the signed claims carry the human actor plus the L1 human
// attestation to the service.
func TestProjectOrgGatewayAuthorizerAndClaims(t *testing.T) {
	var upstreamCalls atomic.Int32
	var mu sync.Mutex
	var gotPath, gotMethod, gotIfMatch string
	var gotHeader http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		upstreamCalls.Add(1)
		mu.Lock()
		gotPath, gotMethod = r.URL.Path, r.Method
		gotIfMatch = r.Header.Get("If-Match")
		gotHeader = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", "org-0")
		_, _ = w.Write([]byte(`{"version":0,"etag":"org-0","groups":[],"assignments":{},"archived":[],"sort":"recent","custom_order":[],"group_orders":{}}`))
	}))
	defer upstream.Close()
	client, err := taskforge.NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		caller     *authpkg.CallerIdentity
		wantStatus int
		wantType   string
		wantActor  string
		wantHuman  string
	}{
		{
			name:       "L2 human",
			caller:     &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", HumanPermissionLevel: 2, Teams: []string{"team-a"}},
			wantStatus: http.StatusOK, wantType: "human", wantActor: "alice",
		},
		{
			name:       "L1 human admin",
			caller:     &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "root", HumanPermissionLevel: 1},
			wantStatus: http.StatusOK, wantType: "system", wantActor: "root", wantHuman: "1",
		},
		{
			name:       "system admin",
			caller:     &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"},
			wantStatus: http.StatusOK, wantType: "system", wantActor: "admin",
		},
		{
			name:       "manager denied",
			caller:     &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "manager"},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "team leader denied",
			caller:     &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead", Team: "team-a"},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "worker denied",
			caller:     &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "w1", WorkerName: "w1", Team: "team-a"},
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "L3 human denied",
			caller:     &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "viewer", HumanPermissionLevel: 3, AccessibleWorkers: []string{"w1"}},
			wantStatus: http.StatusForbidden,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
			mw := authpkg.NewMiddleware(
				&internalStaticAuth{token: "public-token", id: tc.caller},
				authpkg.NewCREnricher(k8s, "default"), authpkg.NewAuthorizer(), k8s, "default")
			srv := NewHTTPServer(":0", ServerDeps{
				Client: k8s, Namespace: "default", AuthMw: mw,
				TaskForgeGateway: taskforge.NewGateway(client), TaskForgeClaimsAudience: "agentteams-service",
			})
			allowed := tc.wantStatus == http.StatusOK
			for _, method := range []string{http.MethodGet, http.MethodPut} {
				before := upstreamCalls.Load()
				var req *http.Request
				if method == http.MethodPut {
					req = httptest.NewRequest(method, "/api/v1/project-org", strings.NewReader(`{"groups":[],"sort":"recent"}`))
					req.Header.Set("If-Match", "org-0")
				} else {
					req = httptest.NewRequest(method, "/api/v1/project-org", nil)
				}
				req.Header.Set("Authorization", "Bearer public-token")
				rec := httptest.NewRecorder()
				srv.Mux.ServeHTTP(rec, req)
				if rec.Code != tc.wantStatus {
					t.Fatalf("%s status = %d, want %d: %s", method, rec.Code, tc.wantStatus, rec.Body.String())
				}
				if !allowed {
					if upstreamCalls.Load() != before {
						t.Fatalf("%s denied caller reached upstream", method)
					}
					continue
				}
				if rec.Header().Get("ETag") != "org-0" {
					t.Fatalf("%s ETag = %q, want org-0", method, rec.Header().Get("ETag"))
				}
				mu.Lock()
				path, gotMethod, ifMatch, header := gotPath, gotMethod, gotIfMatch, gotHeader
				mu.Unlock()
				if path != "/internal/v1/project-org" || gotMethod != method {
					t.Fatalf("upstream = %s %s", gotMethod, path)
				}
				if method == http.MethodPut && ifMatch != "org-0" {
					t.Fatalf("upstream If-Match = %q, want org-0", ifMatch)
				}
				if got := header.Get("X-Atf-Actor-Type"); got != tc.wantType {
					t.Fatalf("X-Atf-Actor-Type = %q, want %q", got, tc.wantType)
				}
				if got := header.Get("X-Atf-Actor"); got != tc.wantActor {
					t.Fatalf("X-Atf-Actor = %q, want %q", got, tc.wantActor)
				}
				if got := header.Get("X-Atf-Human"); got != tc.wantHuman {
					t.Fatalf("X-Atf-Human = %q, want %q", got, tc.wantHuman)
				}
			}
		})
	}
}
