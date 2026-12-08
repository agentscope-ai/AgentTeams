package knowledge

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

// --- test identities (mirror the controller CallerIdentity shapes) ---

func testAdmin() *identity.Identity {
	return &identity.Identity{Role: identity.RoleAdmin, Username: "admin"}
}

func testManager() *identity.Identity {
	return &identity.Identity{Role: identity.RoleManager, Username: "manager", Team: "alpha"}
}

func testL2H1() *identity.Identity {
	return &identity.Identity{
		Role: identity.RoleHuman, HumanPermissionLevel: 2,
		Username: "h1", MatrixUserID: "@h1:test", Teams: []string{"alpha"},
	}
}

func testL2H2() *identity.Identity {
	return &identity.Identity{
		Role: identity.RoleHuman, HumanPermissionLevel: 2,
		Username: "h2", MatrixUserID: "@h2:test", Teams: []string{"beta"},
	}
}

func testWorkerW1() *identity.Identity {
	return &identity.Identity{Role: identity.RoleWorker, Username: "w1", WorkerName: "w1", Team: "alpha"}
}

func testLeaderAlpha() *identity.Identity {
	return &identity.Identity{Role: identity.RoleTeamLeader, Username: "leader", WorkerName: "leader", Team: "alpha"}
}

func testL3() *identity.Identity {
	return &identity.Identity{
		Role: identity.RoleHuman, HumanPermissionLevel: 3,
		Username: "h3", AccessibleWorkers: []string{"w1"},
	}
}

func testHandler(t *testing.T) *Handler {
	t.Helper()
	return &Handler{
		Source: loadFixtureSource(t),
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func serve(h *Handler, method, target string, caller *identity.Identity) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	if caller != nil {
		r = r.WithContext(identity.WithIdentity(r.Context(), caller))
	}
	mux := http.NewServeMux()
	h.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	return rec
}

func decodeInto[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %T: %v (body %q)", out, err, rec.Body.String())
	}
	return out
}

func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d (body %q)", rec.Code, status, rec.Body.String())
	}
	env := decodeInto[httputil.ErrorEnvelope](t, rec)
	if env.Code != code {
		t.Fatalf("code = %q, want %q", env.Code, code)
	}
}

func TestScopesContract(t *testing.T) {
	handler := testHandler(t)
	type want struct {
		present []string
		absent  []string
		reindex bool
	}
	cases := []struct {
		name   string
		caller *identity.Identity
		want   want
	}{
		{
			name: "admin L1 sees every anchor", caller: testAdmin(),
			want: want{
				present: []string{"human:h1", "human:h2", "team:alpha", "team:beta", "agent:w1", "agent:w2", "project:p1", "project:p2"},
				reindex: true,
			},
		},
		{
			name: "manager sees every anchor", caller: testManager(),
			want: want{
				present: []string{"human:h1", "human:h2", "team:alpha", "team:beta", "agent:w1", "agent:w2", "project:p1", "project:p2"},
				reindex: true,
			},
		},
		{
			name: "L2 human sees own human + accessible team/project only", caller: testL2H1(),
			want: want{
				present: []string{"human:h1", "team:alpha", "project:p1"},
				absent:  []string{"human:h2", "team:beta", "agent:w1", "agent:w2", "project:p2"},
			},
		},
		{
			name: "L2 other team", caller: testL2H2(),
			want: want{
				present: []string{"human:h2", "team:beta", "project:p2"},
				absent:  []string{"human:h1", "team:alpha", "agent:w1", "project:p1"},
			},
		},
		{
			name: "worker sees own agent scope only", caller: testWorkerW1(),
			want: want{
				present: []string{"agent:w1"},
				absent:  []string{"agent:w2", "team:alpha", "human:h1", "project:p1"},
			},
		},
		{
			name: "team leader sees team/project/team-agent", caller: testLeaderAlpha(),
			want: want{
				present: []string{"team:alpha", "project:p1", "agent:w1"},
				absent:  []string{"human:h1", "human:h2", "team:beta", "agent:w2", "project:p2"},
			},
		},
		{
			name: "L3 worker-scoped human sees assigned agent only", caller: testL3(),
			want: want{
				present: []string{"agent:w1"},
				absent:  []string{"agent:w2", "human:h1", "team:alpha"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := serve(handler, http.MethodGet, RoutePrefix+"/scopes", tc.caller)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body %q", rec.Code, rec.Body.String())
			}
			body := decodeInto[ScopesResponse](t, rec)
			ids := map[string]Scope{}
			for _, scope := range body.Scopes {
				ids[scope.ID] = scope
			}
			for _, id := range tc.want.present {
				if _, ok := ids[id]; !ok {
					t.Fatalf("scope %q missing from %v", id, ids)
				}
			}
			for _, id := range tc.want.absent {
				if _, ok := ids[id]; ok {
					t.Fatalf("scope %q must be filtered for this caller", id)
				}
			}
			for _, scope := range body.Scopes {
				hasReindex := false
				for _, cap := range scope.Capabilities {
					if cap == "reindex" {
						hasReindex = true
					}
				}
				if hasReindex != tc.want.reindex {
					t.Fatalf("scope %q reindex capability = %v, want %v", scope.ID, hasReindex, tc.want.reindex)
				}
			}
		})
	}

	t.Run("anonymous", func(t *testing.T) {
		rec := serve(handler, http.MethodGet, RoutePrefix+"/scopes", nil)
		wantError(t, rec, http.StatusUnauthorized, httputil.CodeUnauthenticated)
	})
}

func TestTreeContract(t *testing.T) {
	handler := testHandler(t)
	cases := []struct {
		name       string
		caller     *identity.Identity
		target     string
		wantStatus int
		wantCode   string
		wantNodes  int
		wantPaths  []string
		wantNext   bool
	}{
		{name: "admin team tree excludes human", caller: testAdmin(), target: "/team:alpha/tree", wantStatus: 200, wantNodes: 3},
		{name: "L2 team tree same projection", caller: testL2H1(), target: "/team:alpha/tree", wantStatus: 200, wantNodes: 3},
		{name: "group filter", caller: testAdmin(), target: "/team:alpha/tree?group=memory", wantStatus: 200, wantNodes: 2},
		{name: "group filter topic", caller: testAdmin(), target: "/team:alpha/tree?group=topic", wantStatus: 200, wantNodes: 1},
		{name: "human tree sorted by path", caller: testAdmin(), target: "/human:h1/tree", wantStatus: 200, wantNodes: 2,
			wantPaths: []string{"humans/h1/digest/weekly.md", "humans/h1/memory/profile.md"}},
		{name: "worker own agent tree", caller: testWorkerW1(), target: "/agent:w1/tree", wantStatus: 200, wantNodes: 1},
		{name: "L2 other human hidden", caller: testL2H1(), target: "/human:h2/tree", wantStatus: 404, wantCode: httputil.CodeNotFound},
		{name: "L2 agent private hidden", caller: testL2H1(), target: "/agent:w1/tree", wantStatus: 404, wantCode: httputil.CodeNotFound},
		{name: "invalid scope", caller: testAdmin(), target: "/bogus/tree", wantStatus: 400, wantCode: httputil.CodeInvalidRequest},
		{name: "unknown scope", caller: testAdmin(), target: "/team:nope/tree", wantStatus: 404, wantCode: httputil.CodeNotFound},
		{name: "invalid cursor", caller: testAdmin(), target: "/team:alpha/tree?cursor=not-a-cursor", wantStatus: 400, wantCode: httputil.CodeInvalidRequest},
		{name: "anonymous", caller: nil, target: "/team:alpha/tree", wantStatus: 401, wantCode: httputil.CodeUnauthenticated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := serve(handler, http.MethodGet, RoutePrefix+tc.target, tc.caller)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantCode != "" {
				env := decodeInto[httputil.ErrorEnvelope](t, rec)
				if env.Code != tc.wantCode {
					t.Fatalf("code = %q, want %q", env.Code, tc.wantCode)
				}
				return
			}
			body := decodeInto[TreeResponse](t, rec)
			if len(body.Nodes) != tc.wantNodes {
				t.Fatalf("nodes = %d, want %d", len(body.Nodes), tc.wantNodes)
			}
			for i, path := range tc.wantPaths {
				if body.Nodes[i].Path != path {
					t.Fatalf("nodes[%d].path = %q, want %q", i, body.Nodes[i].Path, path)
				}
			}
			if tc.wantNext != (body.NextCursor != "") {
				t.Fatalf("next_cursor = %q", body.NextCursor)
			}
			for _, node := range body.Nodes {
				if strings.HasPrefix(node.Scope, "human:") && strings.HasPrefix(tc.target, "/team:") {
					t.Fatalf("team tree leaked human node %q", node.ID)
				}
			}
		})
	}
}

func TestGraphContract(t *testing.T) {
	handler := testHandler(t)
	cases := []struct {
		name       string
		caller     *identity.Identity
		target     string
		wantStatus int
		wantCode   string
		wantNodes  int
		wantEdges  int
		wantDepth  int
	}{
		{name: "default depth 2", caller: testAdmin(), target: "/team:alpha/graph", wantStatus: 200, wantNodes: 3, wantEdges: 2, wantDepth: 2},
		{name: "L2 same team graph", caller: testL2H1(), target: "/team:alpha/graph", wantStatus: 200, wantNodes: 3, wantEdges: 2, wantDepth: 2},
		{name: "depth 1", caller: testAdmin(), target: "/team:alpha/graph?depth=1", wantStatus: 200, wantNodes: 2, wantEdges: 1, wantDepth: 1},
		{name: "kinds topic", caller: testAdmin(), target: "/team:alpha/graph?kinds=topic", wantStatus: 200, wantNodes: 1, wantEdges: 0, wantDepth: 2},
		{name: "depth too large", caller: testAdmin(), target: "/team:alpha/graph?depth=6", wantStatus: 400, wantCode: httputil.CodeInvalidRequest},
		{name: "depth not a number", caller: testAdmin(), target: "/team:alpha/graph?depth=x", wantStatus: 400, wantCode: httputil.CodeInvalidRequest},
		{name: "unknown kind", caller: testAdmin(), target: "/team:alpha/graph?kinds=unicorn", wantStatus: 400, wantCode: httputil.CodeInvalidRequest},
		{name: "worker own agent graph", caller: testWorkerW1(), target: "/agent:w1/graph", wantStatus: 200, wantNodes: 1, wantEdges: 0, wantDepth: 2},
		{name: "worker other agent hidden", caller: testWorkerW1(), target: "/agent:w2/graph", wantStatus: 404, wantCode: httputil.CodeNotFound},
		{name: "L2 agent private hidden", caller: testL2H1(), target: "/agent:w1/graph", wantStatus: 404, wantCode: httputil.CodeNotFound},
		{name: "anonymous", caller: nil, target: "/team:alpha/graph", wantStatus: 401, wantCode: httputil.CodeUnauthenticated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := serve(handler, http.MethodGet, RoutePrefix+tc.target, tc.caller)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantCode != "" {
				env := decodeInto[httputil.ErrorEnvelope](t, rec)
				if env.Code != tc.wantCode {
					t.Fatalf("code = %q, want %q", env.Code, tc.wantCode)
				}
				return
			}
			body := decodeInto[GraphResponse](t, rec)
			if body.Depth != tc.wantDepth || len(body.Nodes) != tc.wantNodes || len(body.Edges) != tc.wantEdges {
				t.Fatalf("graph = depth %d / %d nodes / %d edges, want %d/%d/%d",
					body.Depth, len(body.Nodes), len(body.Edges), tc.wantDepth, tc.wantNodes, tc.wantEdges)
			}
			if strings.HasPrefix(tc.target, "/team:") {
				for _, node := range body.Nodes {
					if strings.HasPrefix(node.Scope, "human:") {
						t.Fatalf("team graph leaked human node %+v", node)
					}
				}
			}
		})
	}
}

func TestGraphFrozenNodeSchema(t *testing.T) {
	handler := testHandler(t)
	rec := serve(handler, http.MethodGet, RoutePrefix+"/team:alpha/graph", testAdmin())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var raw struct {
		Nodes []map[string]json.RawMessage `json:"nodes"`
		Edges []map[string]json.RawMessage `json:"edges"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	if len(raw.Nodes) == 0 || len(raw.Edges) == 0 {
		t.Fatalf("graph fixture must have nodes and edges, got %d/%d", len(raw.Nodes), len(raw.Edges))
	}
	for _, field := range []string{"id", "kind", "path", "label", "scope", "virtual", "resolved", "indexed"} {
		if _, ok := raw.Nodes[0][field]; !ok {
			t.Fatalf("frozen node schema missing %q in %v", field, raw.Nodes[0])
		}
	}
	originAgentSeen := false
	for _, node := range raw.Nodes {
		if _, ok := node["origin_agent"]; ok {
			originAgentSeen = true
		}
	}
	if !originAgentSeen {
		t.Fatalf("origin_agent must be present when set: %v", raw.Nodes)
	}
	for _, field := range []string{"source", "target", "kind"} {
		if _, ok := raw.Edges[0][field]; !ok {
			t.Fatalf("frozen edge schema missing %q in %v", field, raw.Edges[0])
		}
	}
}

func TestContentContract(t *testing.T) {
	handler := testHandler(t)
	cases := []struct {
		name       string
		caller     *identity.Identity
		target     string
		wantStatus int
		wantCode   string
		check      func(*testing.T, ContentResponse)
	}{
		{
			name: "own human content on PC ref", caller: testAdmin(),
			target: "/human:h1/content?path=humans/h1/memory/profile.md", wantStatus: 200,
			check: func(t *testing.T, body ContentResponse) {
				if body.Content == "" || body.ContentType != "text/markdown" {
					t.Fatalf("content = %q type %q", body.Content, body.ContentType)
				}
				if body.Node.Scope != "human:h1" || body.Node.Kind != KindMemory {
					t.Fatalf("node = %+v", body.Node)
				}
				if body.Revision != "r7" || body.ContentRef == nil || body.ContentRef.Kind != "pc" {
					t.Fatalf("content_ref=%+v revision=%q", body.ContentRef, body.Revision)
				}
			},
		},
		{
			name: "L2 own content", caller: testL2H1(),
			target: "/human:h1/content?path=humans/h1/digest/weekly.md", wantStatus: 200,
		},
		{
			name: "missing path parameter", caller: testAdmin(),
			target: "/human:h1/content", wantStatus: 400, wantCode: httputil.CodeInvalidRequest,
		},
		{
			name: "unknown node", caller: testAdmin(),
			target: "/human:h1/content?path=humans/h1/memory/nope.md", wantStatus: 404, wantCode: httputil.CodeNotFound,
		},
		{
			name: "L2 other human hidden", caller: testL2H1(),
			target: "/human:h2/content?path=humans/h2/memory/notes.md", wantStatus: 404, wantCode: httputil.CodeNotFound,
		},
		{
			name: "team projection hides leaked human node", caller: testAdmin(),
			target: "/team:alpha/content?path=teams/alpha/memory-digest/h1/private.md", wantStatus: 404, wantCode: httputil.CodeNotFound,
		},
		{name: "anonymous", caller: nil, target: "/human:h1/content?path=x", wantStatus: 401, wantCode: httputil.CodeUnauthenticated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := serve(handler, http.MethodGet, RoutePrefix+tc.target, tc.caller)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantCode != "" {
				env := decodeInto[httputil.ErrorEnvelope](t, rec)
				if env.Code != tc.wantCode {
					t.Fatalf("code = %q, want %q", env.Code, tc.wantCode)
				}
				return
			}
			body := decodeInto[ContentResponse](t, rec)
			if body.Path == "" {
				t.Fatalf("content response missing path: %+v", body)
			}
			if tc.check != nil {
				tc.check(t, body)
			}
		})
	}
}

func TestSearchContract(t *testing.T) {
	handler := testHandler(t)
	cases := []struct {
		name         string
		caller       *identity.Identity
		target       string
		wantStatus   int
		wantCode     string
		wantHits     int
		wantDegraded bool
		wantMode     string
	}{
		{name: "human keyword hit", caller: testAdmin(), target: "/human:h1/search?q=private", wantStatus: 200, wantHits: 1, wantMode: "keyword"},
		{name: "team scope excludes human content", caller: testAdmin(), target: "/team:alpha/search?q=private", wantStatus: 200, wantHits: 0, wantMode: "keyword"},
		{name: "hybrid degrades to keyword", caller: testL2H1(), target: "/human:h1/search?q=note&mode=hybrid", wantStatus: 200, wantHits: 2, wantDegraded: true, wantMode: "hybrid"},
		{name: "missing q", caller: testAdmin(), target: "/human:h1/search", wantStatus: 400, wantCode: httputil.CodeInvalidRequest},
		{name: "bad mode", caller: testAdmin(), target: "/human:h1/search?q=note&mode=semantic", wantStatus: 400, wantCode: httputil.CodeInvalidRequest},
		{name: "q too long", caller: testAdmin(), target: "/human:h1/search?q=" + strings.Repeat("a", MaxQueryLen+1), wantStatus: 400, wantCode: httputil.CodeInvalidRequest},
		{name: "hidden scope", caller: testL2H1(), target: "/human:h2/search?q=private", wantStatus: 404, wantCode: httputil.CodeNotFound},
		{name: "invalid scope", caller: testAdmin(), target: "/bogus/search?q=x", wantStatus: 400, wantCode: httputil.CodeInvalidRequest},
		{name: "anonymous", caller: nil, target: "/human:h1/search?q=note", wantStatus: 401, wantCode: httputil.CodeUnauthenticated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := serve(handler, http.MethodGet, RoutePrefix+tc.target, tc.caller)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantCode != "" {
				env := decodeInto[httputil.ErrorEnvelope](t, rec)
				if env.Code != tc.wantCode {
					t.Fatalf("code = %q, want %q", env.Code, tc.wantCode)
				}
				return
			}
			body := decodeInto[SearchResponse](t, rec)
			if len(body.Hits) != tc.wantHits || body.Total != tc.wantHits {
				t.Fatalf("hits = %d total = %d, want %d", len(body.Hits), body.Total, tc.wantHits)
			}
			if body.Degraded != tc.wantDegraded {
				t.Fatalf("degraded = %v, want %v", body.Degraded, tc.wantDegraded)
			}
			if body.Mode != tc.wantMode {
				t.Fatalf("mode = %q, want %q", body.Mode, tc.wantMode)
			}
		})
	}
}

func TestReindexContract(t *testing.T) {
	handler := testHandler(t)
	cases := []struct {
		name       string
		caller     *identity.Identity
		target     string
		wantStatus int
		wantCode   string
		wantNodes  int
	}{
		{name: "admin reindex team", caller: testAdmin(), target: "/team:alpha/reindex", wantStatus: 200, wantNodes: 3},
		{name: "manager reindex human", caller: testManager(), target: "/human:h1/reindex", wantStatus: 200, wantNodes: 2},
		{name: "L2 reindex denied", caller: testL2H1(), target: "/team:alpha/reindex", wantStatus: 403, wantCode: httputil.CodeForbidden},
		{name: "leader reindex denied", caller: testLeaderAlpha(), target: "/team:alpha/reindex", wantStatus: 403, wantCode: httputil.CodeForbidden},
		{name: "worker reindex denied", caller: testWorkerW1(), target: "/agent:w1/reindex", wantStatus: 403, wantCode: httputil.CodeForbidden},
		{name: "unknown scope", caller: testAdmin(), target: "/team:nope/reindex", wantStatus: 404, wantCode: httputil.CodeNotFound},
		{name: "invalid scope", caller: testAdmin(), target: "/bogus/reindex", wantStatus: 400, wantCode: httputil.CodeInvalidRequest},
		{name: "anonymous", caller: nil, target: "/team:alpha/reindex", wantStatus: 401, wantCode: httputil.CodeUnauthenticated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := serve(handler, http.MethodPost, RoutePrefix+tc.target, tc.caller)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantCode != "" {
				env := decodeInto[httputil.ErrorEnvelope](t, rec)
				if env.Code != tc.wantCode {
					t.Fatalf("code = %q, want %q", env.Code, tc.wantCode)
				}
				return
			}
			body := decodeInto[ReindexResponse](t, rec)
			if body.Status != "indexed" || body.Version == "" || body.Nodes != tc.wantNodes {
				t.Fatalf("reindex body = %+v, want status indexed/version/%d nodes", body, tc.wantNodes)
			}
			if body.Changed {
				t.Fatalf("reference source must be idempotent: changed=true on first call")
			}
		})
	}

	t.Run("idempotent version", func(t *testing.T) {
		first := decodeInto[ReindexResponse](t, serve(handler, http.MethodPost, RoutePrefix+"/team:alpha/reindex", testAdmin()))
		second := decodeInto[ReindexResponse](t, serve(handler, http.MethodPost, RoutePrefix+"/team:alpha/reindex", testAdmin()))
		if first.Version != second.Version || second.Changed {
			t.Fatalf("reindex not idempotent: first=%+v second=%+v", first, second)
		}
	})
}

func TestUnwiredBackendContract(t *testing.T) {
	handler := &Handler{
		Source: NewUnwiredSource("PC indexer pending"),
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	routes := []struct {
		method string
		target string
	}{
		{http.MethodGet, RoutePrefix + "/scopes"},
		{http.MethodGet, RoutePrefix + "/team:alpha/tree"},
		{http.MethodGet, RoutePrefix + "/team:alpha/graph"},
		{http.MethodGet, RoutePrefix + "/team:alpha/content?path=x"},
		{http.MethodGet, RoutePrefix + "/team:alpha/search?q=x"},
		{http.MethodPost, RoutePrefix + "/team:alpha/reindex"},
	}
	for _, route := range routes {
		t.Run(route.method+" "+route.target, func(t *testing.T) {
			rec := serve(handler, route.method, route.target, testAdmin())
			wantError(t, rec, http.StatusServiceUnavailable, httputil.CodeUpstreamUnavailable)
			env := decodeInto[httputil.ErrorEnvelope](t, rec)
			if !strings.Contains(env.Message, "not wired") {
				t.Fatalf("message = %q, want the not-wired marker", env.Message)
			}
		})
	}
}

// ensure fmt stays referenced by table names if refactored out.
var _ = fmt.Sprintf
