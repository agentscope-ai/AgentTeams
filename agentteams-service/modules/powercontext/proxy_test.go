package powercontext

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProxyExactRoutes(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "pc.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var gotPath, gotQuery, gotMethod, gotBody string
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotMethod = r.URL.Path, r.URL.RawQuery, r.Method
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})}
	go server.Serve(ln)
	defer server.Close()

	p := &Proxy{Socket: socket}
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/mem/search?limit=5", strings.NewReader(`{"q":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || gotPath != "/v1/atomic-memory/search" || gotQuery != "limit=5" || gotMethod != http.MethodPost || gotBody != `{"q":"x"}` {
		t.Fatalf("proxy = %d path=%q query=%q method=%q body=%q", rec.Code, gotPath, gotQuery, gotMethod, gotBody)
	}

	for _, u := range []string{"/internal/v1/mem/artifacts", "/internal/v1/mem/../scopes", "/v1/scopes"} {
		req := httptest.NewRequest(http.MethodGet, u, nil)
		rec := httptest.NewRecorder()
		p.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s = %d, want 404", u, rec.Code)
		}
	}
}

// TestProxyForwardsIfMatch pins the CAS contract: the conditional-write
// header must reach the upstream PC server verbatim — dropping it turns
// every artifact replace into a 428 PreconditionRequired at the PC side
// (live-verified against d41's real PC server).
func TestProxyForwardsIfMatch(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "pc.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var gotIfMatch string
	var hadIfMatch bool
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIfMatch = r.Header.Get("If-Match")
		hadIfMatch = gotIfMatch != ""
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})}
	go server.Serve(ln)
	defer server.Close()

	p := &Proxy{Socket: socket}
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/mem/scopes/scp_x/artifacts/atomic-memory/art_1", strings.NewReader(`{"content":{"text":"v2"}}`))
	req.Header.Set("If-Match", `"revision:1"`)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !hadIfMatch || gotIfMatch != `"revision:1"` {
		t.Fatalf("If-Match not forwarded to upstream: status=%d had=%v gotIfMatch=%q", rec.Code, hadIfMatch, gotIfMatch)
	}
	req2 := httptest.NewRequest(http.MethodPut, "/internal/v1/mem/scopes/scp_x/artifacts/atomic-memory/art_1", strings.NewReader(`{"content":{"text":"v2"}}`))
	rec2 := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec2, req2)
	if hadIfMatch {
		t.Fatalf("absent If-Match must not be injected upstream: got %q", gotIfMatch)
	}
}

type fakeGuard struct{ ok bool }

func (f fakeGuard) Exists(context.Context, string) (bool, error) { return f.ok, nil }

func TestProxyScopeGuard(t *testing.T) {
	p := &Proxy{Socket: filepath.Join(t.TempDir(), "missing.sock"), ScopeGuard: fakeGuard{}}
	for body, want := range map[string]int{
		"{}":                   http.StatusBadRequest,
		`{"scope_id":"scp_x"}`: http.StatusForbidden,
	} {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/mem/search", strings.NewReader(body))
		rec := httptest.NewRecorder()
		p.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("body %s = %d, want %d", body, rec.Code, want)
		}
	}
}

// TestProxyScopeCreationBypassesGuard pins the scope-creation carve-out:
// POST /internal/v1/mem/scopes names the new scope only in the body, so the
// scope guard (which requires an existing pc_anchors row) must not run;
// the request must reach the upstream PC server. A `break`-out-of-switch
// version of this guard rejected first-time scope creation with 403
// "scope is not anchored", which made every gateway first-write fail with
// 403 "access to this anchor is forbidden".
func TestProxyScopeCreationBypassesGuard(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "pc.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var gotPath, gotBody string
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})}
	go server.Serve(ln)
	defer server.Close()
	p := &Proxy{Socket: socket, ScopeGuard: fakeGuard{ok: false}}
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/mem/scopes",
		strings.NewReader(`{"scope_id":"scp_new","anchor_type":"agent","anchor_id":"a1"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("scope creation with unanchored body scope_id = %d body=%s, want 200 (upstream reached)", rec.Code, rec.Body.String())
	}
	if gotPath != "/v1/scopes" || !strings.Contains(gotBody, `"scope_id":"scp_new"`) {
		t.Fatalf("upstream = %q body=%q, want POST /v1/scopes with body scope_id", gotPath, gotBody)
	}
}

type fakeActors struct{ scope string }

func (f fakeActors) ScopeForString(context.Context, string, string) (string, error) {
	return f.scope, nil
}

func TestProxyActorScope(t *testing.T) {
	p := &Proxy{Socket: filepath.Join(t.TempDir(), "missing.sock"), RequireActor: true, ActorScopes: fakeActors{scope: "scp_1"}}
	cases := []struct {
		name   string
		actor  bool
		scope  string
		status int
	}{
		{"missing actor", false, "scp_1", http.StatusUnauthorized},
		{"wrong scope", true, "scp_2", http.StatusForbidden},
		{"match", true, "scp_1", http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/mem/search", strings.NewReader(`{"scope_id":"`+tc.scope+`"}`))
		if tc.actor {
			req.Header.Set("X-AT-Actor-Type", "project")
			req.Header.Set("X-AT-Actor-ID", "prj_1")
		}
		rec := httptest.NewRecorder()
		p.Handler().ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s = %d, want %d", tc.name, rec.Code, tc.status)
		}
	}
}

func TestProxyUnavailable(t *testing.T) {
	p := &Proxy{Socket: filepath.Join(t.TempDir(), "missing.sock"), Timeout: time.Second}
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/mem/scopes", nil)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable = %d", rec.Code)
	}
}

// TestProxyEntryWriteRoutes pins the W2 G1 proxy projection: platform entry
// writes reach the PC scope/artifact and lifecycle paths.
func TestProxyEntryWriteRoutes(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "pc.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var gotMethod, gotPath string
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})}
	go server.Serve(ln)
	defer server.Close()
	p := &Proxy{Socket: socket}
	for _, tc := range []struct{ method, path, wantPath string }{
		{http.MethodPut, "/internal/v1/mem/scopes/scp_x/artifacts/memory/e1", "/v1/scopes/scp_x/artifacts/memory/e1"},
		{http.MethodPatch, "/internal/v1/mem/scopes/scp_x/artifacts/memory/e1", "/v1/scopes/scp_x/artifacts/memory/e1"},
		{http.MethodDelete, "/internal/v1/mem/scopes/scp_x/artifacts/memory/e1", "/v1/scopes/scp_x/artifacts/memory/e1"},
		{http.MethodPost, "/internal/v1/mem/memory/lifecycle", "/v1/atomic-memory/lifecycle"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"scope_id":"scp_x"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		p.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || gotMethod != tc.method || gotPath != tc.wantPath {
			t.Fatalf("%s %s -> %d method=%q path=%q, want %s %q", tc.method, tc.path, rec.Code, gotMethod, gotPath, tc.method, tc.wantPath)
		}
	}
}
