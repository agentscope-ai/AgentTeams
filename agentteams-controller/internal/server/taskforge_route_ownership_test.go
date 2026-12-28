package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// routeOwnershipMatrix pins the unified route-ownership rule: an existing
// public route changes owner only when the explicit cutover flag AND a
// constructed TaskForge gateway are both present. Gateway configuration
// alone, a flag alone, or an R1 backend alone must keep the legacy handler
// registered; every family must always have exactly one owner (no 404/405
// gaps and no duplicate ServeMux registrations).
func TestTaskForgeRouteOwnershipMatrix(t *testing.T) {
	for _, gwOn := range []bool{false, true} {
		for _, routesOn := range []bool{false, true} {
			for _, listOn := range []bool{false, true} {
				for _, r1 := range []bool{false, true} {
					t.Run(ownershipCaseName(gwOn, routesOn, listOn, r1), func(t *testing.T) {
						testRouteOwnership(t, gwOn, routesOn, listOn, r1)
					})
				}
			}
		}
	}
}

func ownershipCaseName(gwOn, routesOn, listOn, r1 bool) string {
	b := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	return "gw" + b(gwOn) + "_routes" + b(routesOn) + "_list" + b(listOn) + "_r1" + b(r1)
}

func testRouteOwnership(t *testing.T, gwOn, routesOn, listOn, r1 bool) {
	t.Helper()
	stub, up := newStubTaskForge(t)
	client, err := taskforge.NewClient(up.URL, e2eClaimsSecret)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	client.Token = "tf-token"
	var gw *taskforge.Gateway
	if gwOn {
		gw = taskforge.NewGateway(client)
	}
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).Build()
	mw := authpkg.NewMiddleware(&internalStaticAuth{
		token: "public-token",
		id: &authpkg.CallerIdentity{
			MatrixUserID: "@admin:matrix.local", Role: authpkg.RoleAdmin,
			Username: "admin", Teams: []string{"team-a"}, Team: "team-a",
		},
	}, nil, authpkg.NewAuthorizer(), k8s, "default")
	deps := ServerDeps{
		Client: k8s, Namespace: "default", KubeMode: "embedded",
		AuthMw: mw, OSS: &mcLikeOSS{Memory: ossfake.NewMemory()},
		TaskForgeGateway: gw, TaskForgeTaskListCutover: listOn,
		TaskForgeRoutesCutover: routesOn, TaskStateBackendIsR1: r1,
		TaskForgeClaimsAudience: "agentteams-service",
	}
	// NewHTTPServer must not panic for any flag combination (a duplicate
	// owner would trip ServeMux's duplicate-pattern panic).
	srv := NewHTTPServer(":0", deps)

	legacyOwnsSix := gwOn && routesOn
	listOwner := gwOn && (routesOn || listOn)
	createOwner := gwOn && routesOn && !r1
	metaOwner := gwOn && routesOn
	// R3-1: loop control is service-native whenever the gateway is
	// configured, independent of the task-route cutover. With no gateway
	// the family stays registered but fails closed (503) instead of falling
	// back to the retired Loop CRD path.
	loopOwner := gwOn

	type routeCase struct {
		name    string
		method  string
		path    string
		body    string
		gateway bool
		// failClosed marks a service-only family that must answer 503 (not
		// 404 and not a legacy handler) when no gateway is configured.
		failClosed bool
		upstream   string
	}
	cases := []routeCase{
		{name: "get task", method: http.MethodGet, path: "/api/v1/tasks/t1", gateway: legacyOwnsSix, upstream: "/internal/v1/tasks/t1"},
		{name: "submit", method: http.MethodPost, path: "/api/v1/tasks/t1/submit", body: `{}`, gateway: legacyOwnsSix, upstream: "/internal/v1/tasks/t1/submit"},
		{name: "accept", method: http.MethodPost, path: "/api/v1/tasks/t1/accept", body: `{}`, gateway: legacyOwnsSix, upstream: "/internal/v1/tasks/t1/accept"},
		{name: "reject", method: http.MethodPost, path: "/api/v1/tasks/t1/reject", body: `{}`, gateway: legacyOwnsSix, upstream: "/internal/v1/tasks/t1/reject"},
		{name: "cancel", method: http.MethodPost, path: "/api/v1/tasks/t1/cancel", body: `{}`, gateway: legacyOwnsSix, upstream: "/internal/v1/tasks/t1/cancel"},
		{name: "complete", method: http.MethodPost, path: "/api/v1/tasks/t1/complete", body: `{}`, gateway: legacyOwnsSix, upstream: "/internal/v1/tasks/t1/complete"},
		{name: "list", method: http.MethodGet, path: "/api/v1/tasks", gateway: listOwner, upstream: "/internal/v1/tasks"},
		{name: "create", method: http.MethodPost, path: "/api/v1/tasks", body: `{}`, gateway: createOwner, upstream: "/internal/v1/tasks"},
		{name: "task meta write", method: http.MethodPut, path: "/api/v1/tasks/t1/meta", body: `{}`, gateway: metaOwner, upstream: "/internal/v1/tasks/t1/meta"},
		{name: "loop list", method: http.MethodGet, path: "/api/v1/loops", gateway: loopOwner, failClosed: true, upstream: "/internal/v1/loops"},
		{name: "loop get", method: http.MethodGet, path: "/api/v1/loops/l1", gateway: loopOwner, failClosed: true, upstream: "/internal/v1/loops/l1"},
		{name: "loop create", method: http.MethodPost, path: "/api/v1/loops", body: `{}`, gateway: loopOwner, failClosed: true, upstream: "/internal/v1/loops"},
		{name: "loop pause", method: http.MethodPost, path: "/api/v1/loops/l1/pause", body: `{}`, gateway: loopOwner, failClosed: true, upstream: "/internal/v1/loops/l1/pause"},
		{name: "loop resume", method: http.MethodPost, path: "/api/v1/loops/l1/resume", body: `{}`, gateway: loopOwner, failClosed: true, upstream: "/internal/v1/loops/l1/resume"},
		{name: "loop trigger", method: http.MethodPost, path: "/api/v1/loops/l1/trigger", body: `{}`, gateway: loopOwner, failClosed: true, upstream: "/internal/v1/loops/l1/trigger"},
		{name: "loop occurrences", method: http.MethodGet, path: "/api/v1/loops/l1/occurrences", gateway: loopOwner, failClosed: true, upstream: "/internal/v1/loops/l1/occurrences"},
		{name: "loop iterations", method: http.MethodGet, path: "/api/v1/loops/l1/iterations", gateway: loopOwner, failClosed: true, upstream: "/internal/v1/loops/l1/iterations"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Every family must be registered at all times: the auth layer
			// answers 401 instead of the mux answering 404 for a missing route.
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.Mux.ServeHTTP(rec, req)
			if rec.Code == http.StatusNotFound || rec.Code == http.StatusMethodNotAllowed {
				t.Fatalf("route missing for combo: %d %s", rec.Code, rec.Body.String())
			}
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected auth guard (401) before any owner runs, got %d", rec.Code)
			}

			before := stub.calls.Load()
			req = httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer public-token")
			req.Header.Set("Content-Type", "application/json")
			rec = httptest.NewRecorder()
			srv.Mux.ServeHTTP(rec, req)
			after := stub.calls.Load()
			if tc.gateway {
				if after != before+1 {
					t.Fatalf("gateway owner not used: upstream calls %d -> %d, status=%d body=%s", before, after, rec.Code, rec.Body.String())
				}
				if rec.Code != http.StatusCreated {
					t.Fatalf("gateway forward status = %d body=%s", rec.Code, rec.Body.String())
				}
				stub.mu.Lock()
				gotPath, gotMethod := stub.path, stub.method
				stub.mu.Unlock()
				if gotPath != tc.upstream || gotMethod != tc.method {
					t.Fatalf("upstream = %s %s, want %s %s", gotMethod, gotPath, tc.method, tc.upstream)
				}
			} else {
				if after != before {
					t.Fatalf("legacy owner expected, but upstream was called (%d -> %d)", before, after)
				}
				if tc.failClosed && rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("fail-closed loop family = %d body=%s, want 503", rec.Code, rec.Body.String())
				}
			}
		})
	}
}
