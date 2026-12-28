package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const e2eClaimsSecret = "0123456789abcdef"

// stubTaskForge is a real HTTP upstream that records what the gateway sent
// and can switch response behaviour by the whitelisted include query.
type stubTaskForge struct {
	healthy atomic.Bool
	calls   atomic.Int32

	mu      sync.Mutex
	path    string
	method  string
	query   string
	body    string
	auth    string
	sigOK   bool
	headers http.Header
	probes  []taskforge.Claims
}

func newStubTaskForge(t *testing.T) (*stubTaskForge, *httptest.Server) {
	t.Helper()
	return newStubTaskForgeForAudience(t, "agentteams-service")
}

func newStubTaskForgeForAudience(t *testing.T, audience string) (*stubTaskForge, *httptest.Server) {
	t.Helper()
	s := &stubTaskForge{}
	s.healthy.Store(true)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issued, _ := strconv.ParseInt(r.Header.Get("X-Atf-Issued-At"), 10, 64)
		cl := taskforge.Claims{
			Audience:   r.Header.Get("X-Atf-Audience"),
			ProjectUID: r.Header.Get("X-Atf-Project"),
			ActorType:  taskforge.ActorType(r.Header.Get("X-Atf-Actor-Type")),
			ActorID:    r.Header.Get("X-Atf-Actor"),
			OnBehalfOf: r.Header.Get("X-Atf-On-Behalf-Of"),
			TeamID:     r.Header.Get("X-Atf-Team"),
			RequestID:  r.Header.Get("X-Request-Id"),
			TraceID:    r.Header.Get("X-Trace-Id"),
			TokenJTI:   r.Header.Get("X-Atf-Token-Jti"),
			IssuedAt:   issued,
			Human:      r.Header.Get("X-Atf-Human") == "1",
		}
		sigOK := taskforge.Sign(e2eClaimsSecret, cl) == r.Header.Get("X-Atf-Signature")
		if r.URL.Path == "/internal/v1/healthz" {
			if !sigOK || cl.Audience != audience {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			s.mu.Lock()
			s.probes = append(s.probes, cl)
			s.mu.Unlock()
			if !s.healthy.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		s.calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.path, s.method, s.query = r.URL.Path, r.Method, r.URL.RawQuery
		s.body, s.auth, s.sigOK = string(raw), r.Header.Get("Authorization"), sigOK
		s.headers = r.Header.Clone()
		s.mu.Unlock()
		if s.auth != "Bearer tf-token" || !sigOK {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Query().Get("include") {
		case "big":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(make([]byte, 8<<20+1))
		case "badjson":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom"))
		case "headers":
			w.Header().Set("Set-Cookie", "sid=secret")
			w.Header().Set("Location", "http://evil.example/")
			w.Header().Set("WWW-Authenticate", "Basic realm=x")
			w.Header().Set("X-Custom", "kept")
			w.WriteHeader(http.StatusCreated)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"path": s.path, "method": s.method})
		}
	}))
	t.Cleanup(up.Close)
	return s, up
}

const e2eAudience = "custom-service"

func newTaskForgeE2E(t *testing.T, cutover, routesCutover bool) (*stubTaskForge, *httptest.Server) {
	t.Helper()
	stub, up := newStubTaskForgeForAudience(t, e2eAudience)
	client, err := taskforge.NewClient(up.URL, e2eClaimsSecret)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	client.Token = "tf-token"
	gw := taskforge.NewGateway(client)
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).Build()
	mw := authpkg.NewMiddleware(&internalStaticAuth{
		token: "public-token",
		id: &authpkg.CallerIdentity{
			MatrixUserID: "@admin:matrix.local", Role: authpkg.RoleAdmin,
			Username: "admin", Teams: []string{"team-a"}, Team: "team-a",
		},
	}, nil, authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{
		Client: k8s, Namespace: "default", KubeMode: "embedded",
		AuthMw: mw, TaskForgeGateway: gw, TaskForgeTaskListCutover: cutover,
		TaskForgeRoutesCutover:  routesCutover,
		TaskForgeClaimsAudience: e2eAudience,
	})
	ts := httptest.NewServer(srv.Mux)
	t.Cleanup(ts.Close)
	return stub, ts
}

func e2eDo(t *testing.T, ts *httptest.Server, method, path string, body io.Reader, headers map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, body)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	for k, v := range headers {
		if k == "token" {
			continue
		}
		req.Header.Set(k, v)
	}
	if headers["token"] == "1" {
		req.Header.Set("Authorization", "Bearer public-token")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestTaskForgeGatewayE2E_ForwardingAndClaims(t *testing.T) {
	stub, ts := newTaskForgeE2E(t, true, false)

	resp, body := e2eDo(t, ts, http.MethodGet, "/api/v1/taskforge/tasks?limit=5&evil=1&include=echo", nil, map[string]string{"token": "1", "X-Request-Id": "req-1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	stub.mu.Lock()
	path, method, query, sigOK, auth := stub.path, stub.method, stub.query, stub.sigOK, stub.auth
	stub.mu.Unlock()
	if path != "/internal/v1/tasks" || method != http.MethodGet {
		t.Fatalf("upstream = %s %s", method, path)
	}
	if query != "include=echo&limit=5" {
		t.Fatalf("query = %q (whitelist should drop evil=1 and keep order)", query)
	}
	if !sigOK || auth != "Bearer tf-token" {
		t.Fatalf("claims/auth not verified: sigOK=%v auth=%q", sigOK, auth)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}

	resp, body = e2eDo(t, ts, http.MethodGet, "/api/v1/tasks", nil, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("cutover list status = %d body=%s", resp.StatusCode, body)
	}

	resp, body = e2eDo(t, ts, http.MethodPost, "/api/v1/tasks/t1/claim", strings.NewReader(`{"reason":"x"}`), map[string]string{"token": "1", "Idempotency-Key": "idem-1", "If-Match": "3"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("claim status = %d body=%s", resp.StatusCode, body)
	}
	stub.mu.Lock()
	path, method, bodyGot, hdr := stub.path, stub.method, stub.body, stub.headers
	stub.mu.Unlock()
	if path != "/internal/v1/tasks/t1/claim" || method != http.MethodPost {
		t.Fatalf("claim upstream = %s %s", method, path)
	}
	if bodyGot != `{"reason":"x"}` {
		t.Fatalf("claim body = %q", bodyGot)
	}
	if hdr.Get("Idempotency-Key") != "idem-1" || hdr.Get("If-Match") != "3" {
		t.Fatalf("forwarded headers = %v", hdr)
	}

	for _, tc := range []struct{ method, path, upstream string }{
		{http.MethodPost, "/api/v1/tasks/t1/renew", "/internal/v1/tasks/t1/renew"},
		{http.MethodPost, "/api/v1/tasks/t1/attention", "/internal/v1/tasks/t1/attention"},
		{http.MethodGet, "/api/v1/tasks/t1/attention", "/internal/v1/tasks/t1/attention"},
		{http.MethodPost, "/api/v1/tasks/t1/reviews", "/internal/v1/tasks/t1/reviews"},
		{http.MethodGet, "/api/v1/tasks/t1/reviews", "/internal/v1/tasks/t1/reviews"},
		{http.MethodPost, "/api/v1/tasks/t1/block", "/internal/v1/tasks/t1/block"},
		{http.MethodPost, "/api/v1/tasks/t1/unblock", "/internal/v1/tasks/t1/unblock"},
		{http.MethodPost, "/api/v1/tasks/t1/approvals", "/internal/v1/tasks/t1/approvals"},
		{http.MethodPost, "/api/v1/tasks/t1/checkpoints", "/internal/v1/tasks/t1/checkpoints"},
		{http.MethodGet, "/api/v1/tasks/t1/checkpoints/01ARZ3NDEKTSV4RRFFQ69G5FAV", "/internal/v1/tasks/t1/checkpoints/01ARZ3NDEKTSV4RRFFQ69G5FAV"},
		// the restore suffix is now validated and
		// re-attached on the internal path (the service restore endpoint
		// requires it); previously the gateway stripped it, which made
		// the external restore permanently fail with 400.
		{http.MethodPost, "/api/v1/tasks/t1/checkpoints/01ARZ3NDEKTSV4RRFFQ69G5FAV:restore", "/internal/v1/tasks/t1/checkpoints/01ARZ3NDEKTSV4RRFFQ69G5FAV:restore"},
		{http.MethodGet, "/api/v1/config/providers", "/internal/v1/config/providers"},
		{http.MethodPost, "/api/v1/config/providers", "/internal/v1/config/providers"},
		{http.MethodGet, "/api/v1/config/runtime/surfaces", "/internal/v1/config/runtime/surfaces"},
		{http.MethodPost, "/api/v1/config/features", "/internal/v1/config/features"},
	} {
		resp, body := e2eDo(t, ts, tc.method, tc.path, nil, map[string]string{"token": "1"})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("%s status = %d body=%s", tc.path, resp.StatusCode, body)
		}
		stub.mu.Lock()
		gotPath, gotMethod := stub.path, stub.method
		stub.mu.Unlock()
		if gotPath != tc.upstream || gotMethod != tc.method {
			t.Fatalf("%s upstream = %s %s", tc.path, gotMethod, gotPath)
		}
	}

	resp, _ = e2eDo(t, ts, http.MethodGet, "/api/v1/tasks/t1/timeline?limit=2", nil, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("timeline status = %d", resp.StatusCode)
	}

	resp, _ = e2eDo(t, ts, http.MethodPost, "/api/v1/approvals/a1:decide", nil, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("decide status = %d", resp.StatusCode)
	}
	stub.mu.Lock()
	path = stub.path
	stub.mu.Unlock()
	if path != "/internal/v1/approvals/a1:decide" {
		t.Fatalf("decide upstream = %s", path)
	}
}

func TestTaskForgeGatewayE2E_Guards(t *testing.T) {
	stub, ts := newTaskForgeE2E(t, true, false)

	// No bearer -> 401 before any upstream call.
	calls := stub.calls.Load()
	resp, _ := e2eDo(t, ts, http.MethodGet, "/api/v1/taskforge/tasks", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token status = %d", resp.StatusCode)
	}
	if stub.calls.Load() != calls {
		t.Fatalf("unauthorized request reached upstream")
	}

	// Invalid resource id -> 400, no upstream.
	resp, _ = e2eDo(t, ts, http.MethodPost, "/api/v1/tasks/bad!id/claim", nil, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid id status = %d", resp.StatusCode)
	}

	// Request body over 1 MiB -> 413, no upstream. Use an additive TaskForge
	// route: the legacy-named submit path is owned by the legacy handler
	// while ROUTES_CUTOVER is off.
	bigBody := strings.NewReader(strings.Repeat("x", 1<<20+1))
	resp, _ = e2eDo(t, ts, http.MethodPost, "/api/v1/tasks/t1/claim", bigBody, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized request status = %d", resp.StatusCode)
	}

	// Upstream response over 8 MiB -> 502 response_too_large.
	resp, body := e2eDo(t, ts, http.MethodGet, "/api/v1/tasks?include=big", nil, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "taskforge_response_too_large") {
		t.Fatalf("big response = %d %s", resp.StatusCode, body)
	}

	// Non-JSON upstream error -> 502 bad_gateway.
	resp, body = e2eDo(t, ts, http.MethodGet, "/api/v1/tasks?include=badjson", nil, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "taskforge_bad_gateway") {
		t.Fatalf("badjson = %d len=%d body=%q", resp.StatusCode, len(body), body)
	}

	// Header hygiene: cookies/redirects/auth challenges stripped, custom kept.
	resp, _ = e2eDo(t, ts, http.MethodGet, "/api/v1/tasks?include=headers", nil, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("headers case status = %d", resp.StatusCode)
	}
	for _, k := range []string{"Set-Cookie", "Location", "Www-Authenticate"} {
		if v := resp.Header.Get(k); v != "" {
			t.Fatalf("%s leaked: %q", k, v)
		}
	}
	if resp.Header.Get("X-Custom") != "kept" {
		t.Fatalf("X-Custom missing")
	}
}

func TestTaskForgeGatewayE2E_Unhealthy(t *testing.T) {
	stub, up := newStubTaskForge(t)
	stub.healthy.Store(false)
	client, err := taskforge.NewClient(up.URL, e2eClaimsSecret)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	gw := taskforge.NewGateway(client)
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).Build()
	mw := authpkg.NewMiddleware(&internalStaticAuth{token: "public-token", id: &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}}, nil, authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{Client: k8s, Namespace: "default", KubeMode: "embedded", AuthMw: mw, TaskForgeGateway: gw, TaskForgeTaskListCutover: true, TaskForgeClaimsAudience: "agentteams-service"})
	ts := httptest.NewServer(srv.Mux)
	t.Cleanup(ts.Close)

	resp, body := e2eDo(t, ts, http.MethodGet, "/api/v1/taskforge/tasks", nil, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unhealthy status = %d body=%s", resp.StatusCode, body)
	}
	if resp.Header.Get("Retry-After") != "5" {
		t.Fatalf("Retry-After = %q", resp.Header.Get("Retry-After"))
	}
}

func TestTaskForgeGatewayE2E_Status(t *testing.T) {
	stub, ts := newTaskForgeE2E(t, true, false)
	resp, body := e2eDo(t, ts, http.MethodGet, "/api/v1/runner-modules/taskforge/status", nil, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("status body: %v", err)
	}
	if out["enabled"] != true || out["protocol"] != "v1" || out["healthy"] != true {
		t.Fatalf("status body = %s", body)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.probes) != 1 || stub.probes[0].Audience != e2eAudience || stub.probes[0].TokenJTI == "" {
		t.Fatalf("status probe = %+v", stub.probes)
	}
}

func TestTaskForgeGatewayE2E_HealthClaims(t *testing.T) {
	for _, tc := range []struct {
		name     string
		audience string
	}{
		{"legacy", ""},
		{"configured", "custom-service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub, up := newStubTaskForgeForAudience(t, tc.audience)
			client, err := taskforge.NewClient(up.URL, e2eClaimsSecret)
			if err != nil {
				t.Fatal(err)
			}
			gw := taskforge.NewGateway(client)
			gw.HealthAudience = tc.audience
			start := time.Unix(100, 0)
			now := start
			gw.Now = func() time.Time { return now }
			gw.Health.Now = gw.Now
			caller := taskforge.Claims{
				ActorType: taskforge.ActorHuman, ActorID: "admin", Human: true,
				TeamID: "team-a", ProjectUID: "p1", OnBehalfOf: "user",
				Audience: "other", TokenJTI: "caller",
			}
			// The status request shares the first probe. The third request falls on the TTL boundary.
			for _, cl := range []taskforge.Claims{caller, {}, caller} {
				if err := gw.Healthy(t.Context(), cl); err != nil {
					t.Fatal(err)
				}
				now = now.Add(gw.Health.TTL / 2)
			}
			stub.mu.Lock()
			defer stub.mu.Unlock()
			if len(stub.probes) != 2 {
				t.Fatalf("probes = %d, want 2", len(stub.probes))
			}
			for i, probe := range stub.probes {
				want := taskforge.Claims{
					ActorType: taskforge.ActorSystem, ActorID: "controller", Audience: tc.audience,
					IssuedAt: start.Add(time.Duration(i) * gw.Health.TTL).Unix(),
				}
				if tc.audience != "" {
					if probe.TokenJTI == "" || probe.TokenJTI == caller.TokenJTI {
						t.Fatalf("probe %d did not get its own JTI", i)
					}
					want.TokenJTI = probe.TokenJTI
				}
				if probe != want {
					t.Fatalf("probe %d = %+v, want %+v", i, probe, want)
				}
			}
			if tc.audience != "" && stub.probes[0].TokenJTI == stub.probes[1].TokenJTI {
				t.Fatal("health probe reused the previous JTI after cache expiry")
			}
		})
	}
}

var _ = fmt.Sprintf

func TestTaskForgeGatewayE2E_RoutesCutover(t *testing.T) {
	stub, ts := newTaskForgeE2E(t, true, true)
	resp, body := e2eDo(t, ts, http.MethodGet, "/api/v1/projects", nil, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("list projects = %d body=%s", resp.StatusCode, body)
	}
	stub.mu.Lock()
	path := stub.path
	stub.mu.Unlock()
	if path != "/internal/v1/projects" {
		t.Fatalf("list projects path = %q", path)
	}
	resp, body = e2eDo(t, ts, http.MethodPost, "/api/v1/projects/p1/pause", strings.NewReader(`{"source":"user"}`), map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("pause = %d body=%s", resp.StatusCode, body)
	}
	stub.mu.Lock()
	path = stub.path
	stub.mu.Unlock()
	if path != "/internal/v1/projects/p1/pause" {
		t.Fatalf("pause path = %q", path)
	}
	if resp, body = e2eDo(t, ts, http.MethodPost, "/api/v1/tasks", strings.NewReader(`{"project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","title":"t"}`), map[string]string{"token": "1"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create task = %d body=%s", resp.StatusCode, body)
	}
	stub.mu.Lock()
	path = stub.path
	stub.mu.Unlock()
	if path != "/internal/v1/tasks" {
		t.Fatalf("create task path = %q", path)
	}
	if resp, body = e2eDo(t, ts, http.MethodPost, "/api/v1/tasks/t1/assign", strings.NewReader(`{"assignee_type":"worker","assignee_id":"w1"}`), map[string]string{"token": "1"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("assign = %d body=%s", resp.StatusCode, body)
	}
	stub.mu.Lock()
	path = stub.path
	stub.mu.Unlock()
	if path != "/internal/v1/tasks/t1/assign" {
		t.Fatalf("assign path = %q", path)
	}
}

func TestTaskForgeGatewayE2E_RunnerModules(t *testing.T) {
	stub, ts := newTaskForgeE2E(t, true, false)
	resp, body := e2eDo(t, ts, http.MethodGet, "/api/v1/runner-modules/taskforge/modules?module=taskforge", nil, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("modules = %d %s", resp.StatusCode, body)
	}
	stub.mu.Lock()
	path, query := stub.path, stub.query
	stub.mu.Unlock()
	if path != "/internal/v1/self/modules" || !strings.Contains(query, "module=taskforge") {
		t.Fatalf("modules path/query = %q/%q", path, query)
	}
	resp, body = e2eDo(t, ts, http.MethodPost, "/api/v1/runner-modules/taskforge/rollback", strings.NewReader(`{"module":"taskforge"}`), map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("rollback = %d %s", resp.StatusCode, body)
	}
	stub.mu.Lock()
	path = stub.path
	stub.mu.Unlock()
	if path != "/internal/v1/self/rollback" {
		t.Fatalf("rollback path = %q", path)
	}
}

func TestTaskForgeGatewayE2E_OperationsCatalog(t *testing.T) {
	stub, ts := newTaskForgeE2E(t, true, false)
	resp, body := e2eDo(t, ts, http.MethodGet, "/api/v1/operations", nil, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("operations = %d %s", resp.StatusCode, body)
	}
	stub.mu.Lock()
	path := stub.path
	stub.mu.Unlock()
	if path != "/internal/v1/operations" {
		t.Fatalf("path = %q", path)
	}
}

func TestTaskForgeGatewayE2E_ProjectACL(t *testing.T) {
	stub, ts := newTaskForgeE2E(t, true, true)
	resp, body := e2eDo(t, ts, http.MethodGet, "/api/v1/projects/p1/acl", nil, map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("get acl = %d %s", resp.StatusCode, body)
	}
	stub.mu.Lock()
	path := stub.path
	stub.mu.Unlock()
	if path != "/internal/v1/projects/p1/acl" {
		t.Fatalf("get acl path = %q", path)
	}
	resp, body = e2eDo(t, ts, http.MethodPut, "/api/v1/projects/p1/acl", strings.NewReader(`{"members":[{"principal_uid":"m1","role":"viewer"}],"teams":[]}`), map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("put acl = %d %s", resp.StatusCode, body)
	}
	stub.mu.Lock()
	path = stub.path
	stub.mu.Unlock()
	if path != "/internal/v1/projects/p1/acl" {
		t.Fatalf("put acl path = %q", path)
	}
	for _, tc := range []struct {
		method   string
		path     string
		upstream string
	}{
		{http.MethodPost, "/api/v1/projects/p1/acl", "/internal/v1/projects/p1/acl"},
		{http.MethodPatch, "/api/v1/projects/p1/acl/human/h1", "/internal/v1/projects/p1/acl/human/h1"},
		{http.MethodDelete, "/api/v1/projects/p1/acl/team/t1", "/internal/v1/projects/p1/acl/team/t1"},
		{http.MethodPost, "/api/v1/projects/p1/acl/transfer-owner", "/internal/v1/projects/p1/acl/transfer-owner"},
		{http.MethodPost, "/api/v1/projects/p1/acl/leave", "/internal/v1/projects/p1/acl/leave"},
	} {
		resp, body = e2eDo(t, ts, tc.method, tc.path, strings.NewReader(`{"principal_type":"human","principal_uid":"h1","role":"reader"}`), map[string]string{"token": "1"})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("%s %s = %d %s", tc.method, tc.path, resp.StatusCode, body)
		}
		stub.mu.Lock()
		path, gotMethod := stub.path, stub.method
		stub.mu.Unlock()
		if path != tc.upstream || gotMethod != tc.method {
			t.Fatalf("%s %s upstream = %s %s, want %s %s", tc.method, tc.path, gotMethod, path, tc.method, tc.upstream)
		}
	}
}

// TestTaskForgeGatewayE2E_HumanL1Claims pins the privileged-human attestation:
// a Human CR permissionLevel 1 caller is RoleAdmin in the controller, so its
// claim stays ActorSystem for authorization, but carries the signed Human
// flag (v2 canonical) that the service uses for its human-gated writes
// (attention resolve). A raw admin token (HumanPermissionLevel 0) must NOT
// carry the flag.
func TestTaskForgeGatewayE2E_HumanL1Claims(t *testing.T) {
	stub, up := newStubTaskForge(t)
	client, err := taskforge.NewClient(up.URL, e2eClaimsSecret)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	client.Token = "tf-token"
	gw := taskforge.NewGateway(client)
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).Build()
	for _, tc := range []struct {
		name  string
		id    *authpkg.CallerIdentity
		wantH bool
	}{
		{"human-l1", &authpkg.CallerIdentity{MatrixUserID: "@stg-admin:matrix.local", Username: "stg-admin", Role: authpkg.RoleAdmin, HumanPermissionLevel: 1, Teams: []string{"stg-t1"}, Team: "stg-t1"}, true},
		{"raw-admin", &authpkg.CallerIdentity{Username: "admin", Role: authpkg.RoleAdmin}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mw := authpkg.NewMiddleware(&internalStaticAuth{token: "public-token", id: tc.id}, nil, authpkg.NewAuthorizer(), k8s, "default")
			srv := NewHTTPServer(":0", ServerDeps{
				Client: k8s, Namespace: "default", KubeMode: "embedded",
				AuthMw: mw, TaskForgeGateway: gw, TaskForgeTaskListCutover: true,
				TaskForgeRoutesCutover:  true,
				TaskForgeClaimsAudience: "agentteams-service",
			})
			ts := httptest.NewServer(srv.Mux)
			defer ts.Close()
			resp, body := e2eDo(t, ts, http.MethodGet, "/api/v1/tasks/t1/attention", nil, map[string]string{"token": "1"})
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("status = %d body=%s", resp.StatusCode, body)
			}
			stub.mu.Lock()
			hdr, sigOK, path := stub.headers.Clone(), stub.sigOK, stub.path
			stub.mu.Unlock()
			if path != "/internal/v1/tasks/t1/attention" {
				t.Fatalf("upstream path = %q", path)
			}
			if got := hdr.Get("X-Atf-Actor-Type"); got != string(taskforge.ActorSystem) {
				t.Fatalf("actor type = %q, want system", got)
			}
			if got := hdr.Get("X-Atf-Human"); (got == "1") != tc.wantH {
				t.Fatalf("X-Atf-Human = %q, want present=%v", got, tc.wantH)
			}
			if !sigOK {
				t.Fatalf("claims signature not verified (stub rebuilt canonical from headers)")
			}
		})
	}
}

// TestTaskForgeGatewayE2E_CheckpointWrites pins the controller checkpoint
// role gate: L2 humans (owner/admin/reviewer/contributor) and team leaders
// may create/restore checkpoints and reach the service, where the task's
// project ACL decides membership; workers stay denied at the controller.
func TestTaskForgeGatewayE2E_CheckpointWrites(t *testing.T) {
	cases := []struct {
		name      string
		id        *authpkg.CallerIdentity
		allow     bool
		wantActor taskforge.ActorType
	}{
		{
			name: "human L2",
			id: &authpkg.CallerIdentity{
				MatrixUserID: "@pf-own:matrix.local", Username: "pf-own",
				Role: authpkg.RoleHuman, Teams: []string{"team-a"},
			},
			allow: true, wantActor: taskforge.ActorHuman,
		},
		{
			name: "team leader",
			id: &authpkg.CallerIdentity{
				Username: "pf-lead", Role: authpkg.RoleTeamLeader, Team: "team-a",
			},
			allow: true, wantActor: taskforge.ActorLeader,
		},
		{
			name: "worker",
			id: &authpkg.CallerIdentity{
				Username: "pf-work", Role: authpkg.RoleWorker, Team: "team-a",
			},
			allow: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub, up := newStubTaskForge(t)
			client, err := taskforge.NewClient(up.URL, e2eClaimsSecret)
			if err != nil {
				t.Fatalf("client: %v", err)
			}
			client.Token = "tf-token"
			gw := taskforge.NewGateway(client)
			k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).Build()
			mw := authpkg.NewMiddleware(&internalStaticAuth{token: "public-token", id: tc.id}, nil, authpkg.NewAuthorizer(), k8s, "default")
			srv := NewHTTPServer(":0", ServerDeps{
				Client: k8s, Namespace: "default", KubeMode: "embedded",
				AuthMw: mw, TaskForgeGateway: gw, TaskForgeTaskListCutover: true,
				TaskForgeRoutesCutover:  true,
				TaskForgeClaimsAudience: "agentteams-service",
			})
			ts := httptest.NewServer(srv.Mux)
			defer ts.Close()

			if !tc.allow {
				before := stub.calls.Load()
				resp, body := e2eDo(t, ts, http.MethodPost, "/api/v1/tasks/t1/checkpoints", strings.NewReader(`{"kind":"manual","name":"cp"}`), map[string]string{"token": "1"})
				if resp.StatusCode != http.StatusForbidden {
					t.Fatalf("status = %d body=%s", resp.StatusCode, body)
				}
				if stub.calls.Load() != before {
					t.Fatal("denied checkpoint write reached upstream")
				}
				return
			}

			resp, body := e2eDo(t, ts, http.MethodPost, "/api/v1/tasks/t1/checkpoints", strings.NewReader(`{"kind":"manual","name":"cp"}`), map[string]string{"token": "1"})
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("create status = %d body=%s", resp.StatusCode, body)
			}
			stub.mu.Lock()
			path, hdr, sigOK := stub.path, stub.headers.Clone(), stub.sigOK
			stub.mu.Unlock()
			if path != "/internal/v1/tasks/t1/checkpoints" {
				t.Fatalf("create upstream path = %q", path)
			}
			if got := hdr.Get("X-Atf-Actor-Type"); got != string(tc.wantActor) {
				t.Fatalf("actor type = %q, want %s", got, tc.wantActor)
			}
			if !sigOK {
				t.Fatal("claims signature not verified")
			}

			resp, body = e2eDo(t, ts, http.MethodPost, "/api/v1/tasks/t1/checkpoints/cp-1:restore", strings.NewReader(`{"dry_run":true}`), map[string]string{"token": "1"})
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("restore status = %d body=%s", resp.StatusCode, body)
			}
			stub.mu.Lock()
			path = stub.path
			stub.mu.Unlock()
			if path != "/internal/v1/tasks/t1/checkpoints/cp-1:restore" {
				t.Fatalf("restore upstream path = %q", path)
			}
		})
	}
}

// TestTaskForgeGatewayE2E_LegacyImportPreCutover pins the pre-cutover
// migration entry: POST /api/v1/imports/legacy must be reachable when the
// routes cutover flag is off (import -> room/ACL backfill -> cutover), while
// still being registered exactly once after cutover and gated to admins.
func TestTaskForgeGatewayE2E_LegacyImportPreCutover(t *testing.T) {
	for _, tc := range []struct {
		name          string
		routesCutover bool
	}{
		{"pre-cutover", false},
		{"post-cutover", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub, ts := newTaskForgeE2E(t, true, tc.routesCutover)
			resp, body := e2eDo(t, ts, http.MethodPost, "/api/v1/imports/legacy",
				strings.NewReader(`{"path":"shared/projects/p1/meta.json","dir_name":"p1","project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","meta":{"project_id":"p1"}}`),
				map[string]string{"token": "1"})
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("status = %d body=%s", resp.StatusCode, body)
			}
			stub.mu.Lock()
			path, method := stub.path, stub.method
			stub.mu.Unlock()
			if method != http.MethodPost || path != "/internal/v1/imports/legacy" {
				t.Fatalf("upstream = %s %s, want POST /internal/v1/imports/legacy", method, path)
			}
		})
	}
}

// TestTaskForgeGatewayE2E_LegacyImportAdminOnly pins the documented
// global-admin contract: a manager (or any non-admin) must not reach the
// import forward even in the pre-cutover window.
func TestTaskForgeGatewayE2E_LegacyImportAdminOnly(t *testing.T) {
	stub, up := newStubTaskForge(t)
	client, err := taskforge.NewClient(up.URL, e2eClaimsSecret)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	client.Token = "tf-token"
	gw := taskforge.NewGateway(client)
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).Build()
	mw := authpkg.NewMiddleware(&internalStaticAuth{
		token: "public-token",
		id: &authpkg.CallerIdentity{
			MatrixUserID: "@manager:matrix.local", Role: authpkg.RoleManager,
			Username: "manager", Teams: []string{"team-a"}, Team: "team-a",
		},
	}, nil, authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{
		Client: k8s, Namespace: "default", KubeMode: "embedded",
		AuthMw: mw, TaskForgeGateway: gw, TaskForgeTaskListCutover: true,
		TaskForgeRoutesCutover:  false,
		TaskForgeClaimsAudience: "agentteams-service",
	})
	ts := httptest.NewServer(srv.Mux)
	defer ts.Close()
	resp, body := e2eDo(t, ts, http.MethodPost, "/api/v1/imports/legacy",
		strings.NewReader(`{"meta":{"project_id":"p1"}}`), map[string]string{"token": "1"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d body=%s, want 403", resp.StatusCode, body)
	}
	if got := stub.calls.Load(); got != 0 {
		t.Fatalf("non-admin reached the gateway %d times", got)
	}
}

// TestTaskForgeGatewayE2E_TaskMetaWriteCutover pins the BUG-② fix surface:
// under routes cutover, PUT /api/v1/tasks/{id}/meta is owned by the task
// service through the gateway forward — the legacy PutTaskMeta registration
// is skipped (registering both owners of the path would panic the mux at
// startup, which constructing the server below proves avoided), and the
// workbench's If-Match header passes through verbatim to the service's
// dual-mode CAS.
func TestTaskForgeGatewayE2E_TaskMetaWriteCutover(t *testing.T) {
	stub, ts := newTaskForgeE2E(t, true, true)
	resp, body := e2eDo(t, ts, http.MethodPut, "/api/v1/tasks/t1/meta",
		strings.NewReader(`{"status":"submitted"}`),
		map[string]string{"token": "1", "If-Match": "abc123def456abc123def456abc123de"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	stub.mu.Lock()
	path, method := stub.path, stub.method
	ifMatch := stub.headers.Get("If-Match")
	stub.mu.Unlock()
	if method != http.MethodPut || path != "/internal/v1/tasks/t1/meta" {
		t.Fatalf("upstream = %s %s, want PUT /internal/v1/tasks/t1/meta", method, path)
	}
	if ifMatch != "abc123def456abc123def456abc123de" {
		t.Fatalf("If-Match not passed through verbatim: %q", ifMatch)
	}
}

// TestTaskForgeGatewayE2E_TaskMetaLegacySurface pins the other side of the
// same registration decision: with routes cutover OFF the external
// PUT /tasks/{id}/meta stays on the legacy PutTaskMeta surface. The un-
// authenticated call must answer 401 from the authz middleware chain (route
// registered) rather than 404 from the mux (route absent).
func TestTaskForgeGatewayE2E_TaskMetaLegacySurface(t *testing.T) {
	_, ts := newTaskForgeE2E(t, true, false)
	resp, _ := e2eDo(t, ts, http.MethodPut, "/api/v1/tasks/t1/meta", strings.NewReader(`{"status":"submitted"}`), map[string]string{})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 from the legacy authz surface (not 404 from an unregistered route)", resp.StatusCode)
	}
}
