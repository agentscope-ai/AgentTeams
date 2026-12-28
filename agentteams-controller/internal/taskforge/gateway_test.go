package taskforge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func newTestGateway(t *testing.T, healthy bool) (*Gateway, *httptest.Server) {
	t.Helper()
	var gotPath, gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			if !healthy {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{"path": gotPath, "query": gotQuery})
	}))
	client, err := NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	g := NewGateway(client)
	g.Health.TTL = time.Minute
	return g, upstream
}

func TestGatewayRouteRewriteAndQuery(t *testing.T) {
	g, upstream := newTestGateway(t, true)
	defer upstream.Close()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/t1/timeline?limit=5&project_uid=p1&evil=1", nil)
	req = req.WithContext(WithClaims(req.Context(), Claims{ActorType: ActorHuman, ActorID: "h1", IssuedAt: time.Now().Unix()}))
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["path"] != "/internal/v1/tasks/t1/timeline" || out["query"] != "limit=5&project_uid=p1" {
		t.Fatalf("upstream saw %+v", out)
	}
}

// regression: the service task-module list/feed handlers accept
// read-scope filter parameters beyond the original whitelist; the gateway
// must forward them instead of silently dropping them (previously
// ?team_id= / ?assignee_id= / ?roots_only= ... on the task list never
// reached the service, so the filters were dead on the external face).
func TestGatewayForwardsServiceListParams(t *testing.T) {
	g, upstream := newTestGateway(t, true)
	defer upstream.Close()
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/tasks?assignee_id=a1&parent_task_id=pt1&team_id=t1&roots_only=1"+
			"&task_id=e1&team_uid=tu1&tasks=1&caller_team_uid=ct1&cursor=7"+
			"&limit=5&status=planned&evil=1", nil)
	req = req.WithContext(WithClaims(req.Context(), Claims{ActorType: ActorHuman, ActorID: "h1", IssuedAt: time.Now().Unix()}))
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	uq, err := url.ParseQuery(out["query"])
	if err != nil {
		t.Fatalf("upstream query %q: %v", out["query"], err)
	}
	want := map[string]string{
		"assignee_id": "a1", "parent_task_id": "pt1", "team_id": "t1", "roots_only": "1",
		"task_id": "e1", "team_uid": "tu1", "tasks": "1", "caller_team_uid": "ct1",
		"cursor": "7", "limit": "5", "status": "planned",
	}
	for k, v := range want {
		if uq.Get(k) != v {
			t.Fatalf("upstream did not receive %s=%q; upstream saw %q", k, v, out["query"])
		}
	}
	if uq.Has("evil") {
		t.Fatalf("non-whitelisted param leaked upstream: %q", out["query"])
	}
}

// The model-catalog read face forwards its ATHP-MODEL query filters only.
func TestGatewayModelCatalogQuery(t *testing.T) {
	g, upstream := newTestGateway(t, true)
	defer upstream.Close()
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/model-catalog?provider=higress&model=qwen3.8-max&templateId=qwen%2Fqwen3.8-max&evil=1", nil)
	req = req.WithContext(WithClaims(req.Context(), Claims{ActorType: ActorHuman, ActorID: "h1", IssuedAt: time.Now().Unix()}))
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["path"] != "/internal/v1/model-catalog" {
		t.Fatalf("upstream path = %q", out["path"])
	}
	uq, err := url.ParseQuery(out["query"])
	if err != nil {
		t.Fatalf("upstream query %q: %v", out["query"], err)
	}
	for key, want := range map[string]string{
		"provider":   "higress",
		"model":      "qwen3.8-max",
		"templateId": "qwen/qwen3.8-max",
	} {
		if uq.Get(key) != want {
			t.Fatalf("upstream did not receive %s=%q; query=%q", key, want, out["query"])
		}
	}
	if uq.Has("evil") {
		t.Fatalf("non-whitelisted model-catalog param leaked upstream: %q", out["query"])
	}
}

// regression: /api/v1/occurrences/{oid} declares the
// path variable as {oid}; the old fixed-name read in forward() never saw
// it, so the upstream path became the literal "%!s(MISSING)" and the
// endpoint was permanently 404. The fix derives variable names from the
// matched route pattern, so any declared name forwards correctly.
func TestGatewayForwardsOccurrenceVarName(t *testing.T) {
	g, upstream := newTestGateway(t, true)
	defer upstream.Close()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/occurrences/01ARZ3NDEKTSV4RRFFQ69G5FAV", nil)
	req = req.WithContext(WithClaims(req.Context(), Claims{ActorType: ActorHuman, ActorID: "h1", IssuedAt: time.Now().Unix()}))
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["path"] != "/internal/v1/occurrences/01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Fatalf("upstream saw %+v", out)
	}
}

func TestGatewayRejectsInvalidOccurrenceVarName(t *testing.T) {
	g, upstream := newTestGateway(t, true)
	defer upstream.Close()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/occurrences/-bad", nil)
	req = req.WithContext(WithClaims(req.Context(), Claims{ActorType: ActorHuman, ActorID: "h1", IssuedAt: time.Now().Unix()}))
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid oid = %d (want 400)", rec.Code)
	}
}

func TestPatternVars(t *testing.T) {
	cases := map[string][]string{
		"GET /api/v1/tasks":                             {},
		"GET /api/v1/tasks/{id}/timeline":               {"id"},
		"GET /api/v1/occurrences/{oid}":                 {"oid"},
		"POST /api/v1/loops/{name}/occurrences":         {"name"},
		"GET /api/v1/workflows/{id}/workstreams/{name}": {"id", "name"},
	}
	for in, want := range cases {
		got := patternVars(in)
		if len(got) != len(want) {
			t.Fatalf("patternVars(%q) = %v (len %d), want %v", in, got, len(got), want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("patternVars(%q)[%d] = %q, want %q", in, i, got[i], want[i])
			}
		}
	}
}

func TestGatewayRejectsTraversalID(t *testing.T) {
	if resourceID.MatchString("..") || resourceID.MatchString(".") || resourceID.MatchString("-bad") {
		t.Fatal("resource id regex accepted a traversal/leading-punctuation id")
	}
	if !resourceID.MatchString("t1") || !resourceID.MatchString("A_b-1.2") {
		t.Fatal("resource id regex rejected a valid id")
	}
}

func TestKnowledgeScopeIDAllowsUnifiedScopeKinds(t *testing.T) {
	for _, id := range []string{"agent:w1", "human:alice", "team:01M9", "project:proj-1"} {
		if !knowledgeScopeID.MatchString(id) {
			t.Fatalf("knowledgeScopeID rejected %q", id)
		}
	}
	for _, id := range []string{"w1", "agent:", "unknown:x", "agent:w/1", "agent:w?x"} {
		if knowledgeScopeID.MatchString(id) {
			t.Fatalf("knowledgeScopeID accepted %q", id)
		}
	}
}

func TestGatewayMissingClaimsAndUnhealthy(t *testing.T) {
	g, upstream := newTestGateway(t, false)
	defer upstream.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/claim", nil)
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing claims = %d", rec.Code)
	}
	req = req.WithContext(WithClaims(req.Context(), Claims{ActorType: ActorWorker, ActorID: "w1", IssuedAt: time.Now().Unix()}))
	rec = httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("unhealthy = %d retry=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
}

func TestGatewayStatus(t *testing.T) {
	g, upstream := newTestGateway(t, true)
	defer upstream.Close()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/runner-modules/taskforge/status", nil)
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !json.Valid(rec.Body.Bytes()) {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if out["version"] == "" || out["version"] == nil {
		t.Fatalf("status version = %v, want a build version", out["version"])
	}
	if out["protocol"] != "v1" || out["enabled"] != true {
		t.Fatalf("status = %v", out)
	}
}

func TestGatewayResponseHeaderHygiene(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		w.Header().Set("ETag", "v1")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("Set-Cookie", "tf=secret; Path=/")
		w.Header().Set("Location", "http://taskforge.internal:8099/elsewhere")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("WWW-Authenticate", "Basic realm=taskforge")
		w.Header().Set("X-Atf-ACL-Hidden", "1")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer upstream.Close()
	client, err := NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	g := NewGateway(client)
	g.Health.TTL = time.Minute
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/t1", nil)
	req = req.WithContext(WithClaims(req.Context(), Claims{ActorType: ActorHuman, ActorID: "h1", IssuedAt: time.Now().Unix()}))
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	for _, h := range []string{"Set-Cookie", "Location", "X-Frame-Options", "Access-Control-Allow-Origin", "WWW-Authenticate", "X-Atf-ACL-Hidden"} {
		if v := rec.Header().Get(h); v != "" {
			t.Fatalf("%s leaked to the caller: %q", h, v)
		}
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control = %q, want no-store", got)
	}
	if rec.Header().Get("ETag") != "v1" || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("useful headers dropped: %v", rec.Header())
	}
}

func TestGatewayDecideApproval(t *testing.T) {
	g, upstream := newTestGateway(t, true)
	defer upstream.Close()
	claims := WithClaims(context.TODO(), Claims{ActorType: ActorHuman, ActorID: "h1", IssuedAt: time.Now().Unix()})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/approvals/a1", nil)
	req = req.WithContext(claims)
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing decide suffix = %d, want 404", rec.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/v1/approvals/..:decide", nil)
	req = req.WithContext(claims)
	rec = httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad approval id = %d, want 400", rec.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/v1/approvals/a1:decide", nil)
	req = req.WithContext(claims)
	rec = httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("decide = %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["path"] != "/internal/v1/approvals/a1:decide" {
		t.Fatalf("upstream path = %q", out["path"])
	}
}

func TestGatewayBodyCaps(t *testing.T) {
	g, upstream := newTestGateway(t, true)
	defer upstream.Close()
	claims := WithClaims(context.TODO(), Claims{ActorType: ActorWorker, ActorID: "w1", IssuedAt: time.Now().Unix()})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/claim", strings.NewReader(strings.Repeat("x", 1<<20)))
	req = req.WithContext(claims)
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("1 MiB body = %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/claim", strings.NewReader(strings.Repeat("x", 1<<20+1)))
	req = req.WithContext(claims)
	rec = httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("1 MiB+1 body = %d, want 413", rec.Code)
	}
}

func TestGatewayUpstreamErrorMapping(t *testing.T) {
	var empty bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		if !empty {
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "not_found"}})
		}
	}))
	defer upstream.Close()
	client, err := NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	g := NewGateway(client)
	g.Health.TTL = time.Minute
	claims := WithClaims(context.TODO(), Claims{ActorType: ActorHuman, ActorID: "h1", IssuedAt: time.Now().Unix()})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/t1", nil)
	req = req.WithContext(claims)
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("json 404 = %d, want 404", rec.Code)
	}
	empty = true
	req = httptest.NewRequest(http.MethodGet, "/api/v1/tasks/t1", nil)
	req = req.WithContext(claims)
	rec = httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("empty 404 = %d, want 502", rec.Code)
	}
}

func TestGatewayResponseCap(t *testing.T) {
	big := make([]byte, 8<<20+1)
	for i := range big {
		big[i] = 'x'
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		_, _ = w.Write(big)
	}))
	defer upstream.Close()
	client, err := NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	g := NewGateway(client)
	g.Health.TTL = time.Minute
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/t1", nil)
	req = req.WithContext(WithClaims(req.Context(), Claims{ActorType: ActorHuman, ActorID: "h1", IssuedAt: time.Now().Unix()}))
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("8 MiB+1 response = %d, want 502", rec.Code)
	}
}

func TestGatewayForwardsMemoryAnchorRoutes(t *testing.T) {
	g, upstream := newTestGateway(t, true)
	defer upstream.Close()
	for _, tc := range []struct{ method, path, want string }{
		{http.MethodGet, "/api/v1/memory/anchors", "/internal/v1/mem/anchors"},
		{http.MethodGet, "/api/v1/memory/anchors/human:alice/entries", "/internal/v1/mem/anchors/human:alice/entries"},
		{http.MethodPost, "/api/v1/memory/anchors/agent:w1/entries", "/internal/v1/mem/anchors/agent:w1/entries"},
		{http.MethodPut, "/api/v1/memory/anchors/team:t1/entries/ent-1", "/internal/v1/mem/anchors/team:t1/entries/ent-1"},
		{http.MethodDelete, "/api/v1/memory/anchors/project:p1/entries/ent-1", "/internal/v1/mem/anchors/project:p1/entries/ent-1"},
		// 1412 §5.3 contribution + promotion face.
		{http.MethodPost, "/api/v1/memory/anchors/team:t1/contributions", "/internal/v1/mem/anchors/team:t1/contributions"},
		{http.MethodPost, "/api/v1/memory/anchors/team:t1/promote", "/internal/v1/mem/anchors/team:t1/promote"},
		// 1412 §4.4 outbox cursor face: plain forward, no anchor
		// validation (the query carries since/limit only).
		{http.MethodGet, "/api/v1/memory/events?since=3&limit=200", "/internal/v1/mem/events"},
		// 1412 §4.1 L196 + §4.4 L227 async export job face:
		// POST export goes through the anchor validator; GET exports/{job_id}
		// is a plain resource-id forward (digits pass resourceID).
		{http.MethodPost, "/api/v1/memory/anchors/human:alice/export", "/internal/v1/mem/anchors/human:alice/export"},
		{http.MethodGet, "/api/v1/memory/exports/42", "/internal/v1/mem/exports/42"},
		// 1412 §4.1 single-entry read + dedicated search face.
		{http.MethodGet, "/api/v1/memory/anchors/human:alice/entries/ent-1", "/internal/v1/mem/anchors/human:alice/entries/ent-1"},
		{http.MethodGet, "/api/v1/memory/anchors/team:t1/search?q=foo&mode=hybrid", "/internal/v1/mem/anchors/team:t1/search"},
		// 1412 §4.3 Ops face: L1-only routes; the L1 gate is
		// enforced service-side, the controller just forwards.
		{http.MethodGet, "/api/v1/ops/memory/backends", "/internal/v1/mem/ops/backends"},
		{http.MethodGet, "/api/v1/ops/memory/anchors/human:alice", "/internal/v1/mem/ops/anchors/human:alice"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req = req.WithContext(WithClaims(req.Context(), Claims{ActorType: ActorHuman, ActorID: "alice", IssuedAt: time.Now().Unix()}))
		rec := httptest.NewRecorder()
		g.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: status=%d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		var out map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if out["path"] != tc.want {
			t.Fatalf("%s %s: upstream path=%q, want %q", tc.method, tc.path, out["path"], tc.want)
		}
	}
}

func TestGatewayRejectsInvalidMemoryAnchor(t *testing.T) {
	g, upstream := newTestGateway(t, true)
	defer upstream.Close()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/memory/anchors/global:x/entries", nil)
	req = req.WithContext(WithClaims(req.Context(), Claims{ActorType: ActorHuman, ActorID: "alice", IssuedAt: time.Now().Unix()}))
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d %s", rec.Code, rec.Body.String())
	}
}

// TestGatewayForwardsProjectArtifactsPaging pins the R3 artifact registry
// read face through the gateway: /api/v1/projects/{id}/artifacts forwards to
// the service project aggregate, and both limit and offset reach it.
func TestGatewayForwardsProjectArtifactsPaging(t *testing.T) {
	g, upstream := newTestGateway(t, true)
	defer upstream.Close()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/artifacts?limit=2&offset=2&evil=1", nil)
	req = req.WithContext(WithClaims(req.Context(), Claims{ActorType: ActorHuman, ActorID: "h1", IssuedAt: time.Now().Unix()}))
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["path"] != "/internal/v1/projects/p1/artifacts" {
		t.Fatalf("upstream path = %q", out["path"])
	}
	uq, err := url.ParseQuery(out["query"])
	if err != nil {
		t.Fatalf("upstream query %q: %v", out["query"], err)
	}
	if uq.Get("limit") != "2" || uq.Get("offset") != "2" || uq.Get("evil") != "" {
		t.Fatalf("upstream query = %q, want limit=2&offset=2 only", out["query"])
	}
}

// TestGatewayHealthySetsConfiguredAudience is a regression test for the
// #1811 report: with a v1 audience configured and legacy claims disabled
// service-side, Healthy() minted audience-less (v0) health claims, the
// healthz probe was rejected, and every proxied read 503'd with
// healthy:false. The probe must carry the configured audience, keep the
// system/controller actor, and let the client mint the JTI.
func TestGatewayHealthySetsConfiguredAudience(t *testing.T) {
	const secret = "0123456789abcdef"
	var got http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/v1/healthz" {
			got = r.Header.Clone()
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()

	client, err := NewClient(upstream.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	g := NewGateway(client)
	g.Audience = "agentteams-service"
	if err := g.Healthy(context.Background(), Claims{}); err != nil {
		t.Fatalf("Healthy: %v", err)
	}
	if got.Get("X-Atf-Audience") != "agentteams-service" {
		t.Fatalf("X-Atf-Audience = %q, want agentteams-service", got.Get("X-Atf-Audience"))
	}
	if got.Get("X-Atf-Actor-Type") != "system" || got.Get("X-Atf-Actor") != "controller" {
		t.Fatalf("actor = %q/%q, want system/controller", got.Get("X-Atf-Actor-Type"), got.Get("X-Atf-Actor"))
	}
	if got.Get("X-Atf-Token-Jti") == "" {
		t.Fatal("health probe carried no client-minted JTI")
	}
	issuedAt, err := strconv.ParseInt(got.Get("X-Atf-Issued-At"), 10, 64)
	if err != nil {
		t.Fatalf("X-Atf-Issued-At: %v", err)
	}
	probe := Claims{
		Audience:  got.Get("X-Atf-Audience"),
		ActorType: ActorType(got.Get("X-Atf-Actor-Type")),
		ActorID:   got.Get("X-Atf-Actor"),
		TokenJTI:  got.Get("X-Atf-Token-Jti"),
		IssuedAt:  issuedAt,
	}
	if !probe.IsV1() {
		t.Fatal("health probe claims are not v1")
	}
	if err := Verify(secret, probe, got.Get("X-Atf-Signature"), time.Now()); err != nil {
		t.Fatalf("health probe signature: %v", err)
	}
}

// TestGatewayHealthyLegacyWithoutAudience pins the pre-fix behaviour when
// no audience is configured: the probe stays legacy (v0) and sends no
// X-Atf-Audience header.
func TestGatewayHealthyLegacyWithoutAudience(t *testing.T) {
	var got http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer upstream.Close()

	client, err := NewClient(upstream.URL, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	g := NewGateway(client)
	if err := g.Healthy(context.Background(), Claims{}); err != nil {
		t.Fatalf("Healthy: %v", err)
	}
	if _, present := got["X-Atf-Audience"]; present {
		t.Fatalf("legacy health probe sent X-Atf-Audience: %v", got)
	}
}
