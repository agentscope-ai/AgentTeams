package reme

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStore is the in-memory Store used by proxy tests.
type fakeStore struct {
	mu   sync.Mutex
	rows map[string]*AgentConfig
}

func newFakeStore(rows ...*AgentConfig) *fakeStore {
	f := &fakeStore{rows: map[string]*AgentConfig{}}
	for _, r := range rows {
		f.rows[r.AgentID] = r
	}
	return f
}

func (f *fakeStore) Get(_ context.Context, agentID string) (*AgentConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.rows[agentID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *row
	return &cp, nil
}

func (f *fakeStore) Put(_ context.Context, cfg *AgentConfig) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *cfg
	f.rows[cfg.AgentID] = &cp
	return nil
}

func (f *fakeStore) List(context.Context) ([]*AgentConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*AgentConfig, 0, len(f.rows))
	for _, r := range f.rows {
		cp := *r
		out = append(out, &cp)
	}
	return out, nil
}

func (f *fakeStore) MarkActive(_ context.Context, agentID string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.rows[agentID]; ok {
		r.LastActiveAt = &at
	}
	return nil
}

func (f *fakeStore) SetPullGeneration(_ context.Context, agentID string, generation int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.rows[agentID]; ok {
		r.S3PullGen = generation
	}
	return nil
}

func (f *fakeStore) BumpGeneration(_ context.Context, agentID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.rows[agentID]; ok {
		r.S3Generation++
	}
	return nil
}

func (f *fakeStore) SetStatus(_ context.Context, agentID, status string, expectedVersion int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rows[agentID]
	if !ok {
		return 0, ErrNotFound
	}
	if r.Version != expectedVersion {
		return 0, ErrCAS
	}
	r.Status = status
	r.Version++
	return r.Version, nil
}

// proxyFixture boots an upstream fake ReMe, a manager with a row + process
// state, and returns the proxy handler plus a recorder for upstream headers.
type proxyFixture struct {
	handler  http.Handler
	upstream *httptest.Server
	lastHdr  http.Header
	lastPath string
	lastBody string
	mu       sync.Mutex
}

func newProxyFixture(t *testing.T, token string) *proxyFixture {
	t.Helper()
	fx := &proxyFixture{}
	fx.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fx.mu.Lock()
		fx.lastHdr = r.Header.Clone()
		fx.lastPath = r.URL.Path
		fx.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(fx.upstream.Close)
	u, err := url.Parse(fx.upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("upstream port: %v", err)
	}
	row := &AgentConfig{
		AgentID:      "agent-a",
		WorkspaceDir: "/data/reme/agent-a",
		Endpoint:     "/internal/v1/reme/agent-a",
		ReMePort:     port,
		APIToken:     token,
		Status:       StatusRunning,
		Version:      1,
	}
	mgr := NewManager(newFakeStore(row), Config{}, nil)
	mgr.procs["agent-a"] = &proc{cfg: row, state: "running"}
	fx.handler = NewProxy(mgr).Handler()
	return fx
}

func (fx *proxyFixture) do(method, path string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(`{"q":"x"}`))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	fx.handler.ServeHTTP(rec, req)
	return rec
}

func TestProxyRejectsMissingOrWrongToken(t *testing.T) {
	fx := newProxyFixture(t, "durable-token-abc")
	cases := []struct {
		name string
		hdr  map[string]string
	}{
		{"no credential", nil},
		{"wrong bearer", map[string]string{"Authorization": "Bearer wrong"}},
		{"wrong x-reme header", map[string]string{"X-ReMe-API-Token": "wrong"}},
		{"basic scheme ignored", map[string]string{"Authorization": "Basic dzp6"}},
		{"internal-token-looking bearer", map[string]string{"Authorization": "Bearer service-internal-token"}},
	}
	for _, tc := range cases {
		rec := fx.do(http.MethodPost, "/internal/v1/reme/agent-a/search", tc.hdr)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401 (%s)", tc.name, rec.Code, rec.Body.String())
		}
		if fx.lastPath != "" {
			t.Errorf("%s: upstream must not be called", tc.name)
		}
	}
}

func TestProxyUnknownAgentIsIndistinguishableFromBadToken(t *testing.T) {
	fx := newProxyFixture(t, "durable-token-abc")
	rec := fx.do(http.MethodPost, "/internal/v1/reme/no-such-agent/search",
		map[string]string{"Authorization": "Bearer durable-token-abc"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown agent status = %d, want 401", rec.Code)
	}
}

func TestProxyValidBearerForwardsAndInjectsDurableToken(t *testing.T) {
	fx := newProxyFixture(t, "durable-token-abc")
	rec := fx.do(http.MethodPost, "/internal/v1/reme/agent-a/search", map[string]string{
		"Authorization":    "Bearer durable-token-abc",
		"X-ReMe-API-Token": "client-spoofed",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	fx.mu.Lock()
	got := fx.lastHdr.Get("X-ReMe-API-Token")
	path := fx.lastPath
	fx.mu.Unlock()
	if got != "durable-token-abc" {
		t.Errorf("upstream X-ReMe-API-Token = %q, want durable token", got)
	}
	if path != "/search" {
		t.Errorf("upstream path = %q, want /search", path)
	}
}

func TestProxyValidXReMeHeaderForwards(t *testing.T) {
	fx := newProxyFixture(t, "durable-token-abc")
	rec := fx.do(http.MethodPost, "/internal/v1/reme/agent-a/write",
		map[string]string{"X-ReMe-API-Token": "durable-token-abc"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
}

func TestProxyFailsClosedWhenNotRunning(t *testing.T) {
	// Row exists but the process is absent: the proxy must fail closed.
	row := &AgentConfig{
		AgentID: "agent-b", WorkspaceDir: "/data/reme/agent-b",
		Endpoint: "/internal/v1/reme/agent-b", ReMePort: 1,
		APIToken: "tok-b", Status: StatusProvisioned, Version: 1,
	}
	mgr := NewManager(newFakeStore(row), Config{}, nil)
	h := NewProxy(mgr).Handler()
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/reme/agent-b/search", nil)
	req.Header.Set("Authorization", "Bearer tok-b")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", rec.Code, rec.Body.String())
	}
}

// Lazy start (doc 10 §6): a reclaimed agent comes back on the next
// authenticated request. Without a configured venv the wake fails and the
// proxy must fail closed with 503 (not 200), while a running agent still
// passes straight through.
func TestProxyLazyStartsReclaimedAgent(t *testing.T) {
	row := &AgentConfig{
		AgentID: "agent-r", WorkspaceDir: "/data/reme/agent-r",
		Endpoint: "/internal/v1/reme/agent-r", ReMePort: 1,
		APIToken: "tok-r", Status: StatusReclaimed, Version: 3,
	}
	mgr := NewManager(newFakeStore(row), Config{}, nil)
	h := NewProxy(mgr).Handler()
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/reme/agent-r/search", nil)
	req.Header.Set("Authorization", "Bearer tok-r")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "wake failed") {
		t.Fatalf("expected a wake attempt in the error: %s", rec.Body.String())
	}
}

// A degraded agent is never auto-started: only an explicit /activate retries.
func TestProxyDegradedAgentIsFailClosed(t *testing.T) {
	row := &AgentConfig{
		AgentID: "agent-d", WorkspaceDir: "/data/reme/agent-d",
		Endpoint: "/internal/v1/reme/agent-d", ReMePort: 1,
		APIToken: "tok-d", Status: StatusDegraded, Version: 4,
	}
	mgr := NewManager(newFakeStore(row), Config{}, nil)
	mgr.procs["agent-d"] = &proc{cfg: row, state: "degraded"}
	h := NewProxy(mgr).Handler()
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/reme/agent-d/search", nil)
	req.Header.Set("Authorization", "Bearer tok-d")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "degraded") {
		t.Fatalf("expected degraded in the error: %s", rec.Body.String())
	}
}
