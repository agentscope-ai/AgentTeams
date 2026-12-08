// Package knowledge_test is the W4 knowledge end-to-end test: it serves the
// six frozen routes through the real kernel HTTP face (httpapi + identity
// middleware + response envelope) over httptest, with the reference in-memory
// projection as the fake PC/ReMe backend. Nothing here touches PC, MySQL or a
// container: it proves the contract, the Entry/api bearer chain and the
// L1/L2/worker/leader scope isolation over HTTP.
package knowledge_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httpapi"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/knowledge"
)

const fixturePath = "testdata/fixture.json"

// fakeReviewer stands in for the controller token-review exchange.
type fakeReviewer struct {
	identities map[string]*identity.Identity
}

func (f *fakeReviewer) TokenReview(_ context.Context, token string) (*identity.Identity, error) {
	id, ok := f.identities[token]
	if !ok {
		return nil, errors.New("token rejected by fake controller")
	}
	cloned := *id
	return &cloned, nil
}

type e2eEnv struct {
	server *httptest.Server
}

func newE2E(t *testing.T) *e2eEnv {
	t.Helper()
	source := knowledge.NewMemorySource()
	if err := source.LoadFile(fixturePath); err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	handler := &knowledge.Handler{
		Source: source,
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	reviewer := &fakeReviewer{identities: map[string]*identity.Identity{
		"admin-token": {Role: identity.RoleAdmin, Username: "admin"},
		"manager-token": {
			Role: identity.RoleManager, Username: "manager", Team: "alpha",
		},
		"h1-token": {
			Role: identity.RoleHuman, HumanPermissionLevel: 2,
			Username: "h1", MatrixUserID: "@h1:test", Teams: []string{"alpha"},
		},
		"h2-token": {
			Role: identity.RoleHuman, HumanPermissionLevel: 2,
			Username: "h2", MatrixUserID: "@h2:test", Teams: []string{"beta"},
		},
		"worker-w1-token": {Role: identity.RoleWorker, Username: "w1", WorkerName: "w1", Team: "alpha"},
		"leader-token":    {Role: identity.RoleTeamLeader, Username: "leader", WorkerName: "leader", Team: "alpha"},
	}}
	api := httpapi.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	authed := identity.Middleware(identity.NewCache(reviewer))
	api.Mount("GET "+knowledge.RoutePrefix+"/scopes", authed(handler.ScopesHTTP()))
	api.Mount("GET "+knowledge.RoutePrefix+"/{scope}/tree", authed(handler.TreeHTTP()))
	api.Mount("GET "+knowledge.RoutePrefix+"/{scope}/graph", authed(handler.GraphHTTP()))
	api.Mount("GET "+knowledge.RoutePrefix+"/{scope}/content", authed(handler.ContentHTTP()))
	api.Mount("GET "+knowledge.RoutePrefix+"/{scope}/search", authed(handler.SearchHTTP()))
	api.Mount("POST "+knowledge.RoutePrefix+"/{scope}/reindex", authed(handler.ReindexHTTP()))
	server := httptest.NewServer(api.Handler())
	t.Cleanup(server.Close)
	return &e2eEnv{server: server}
}

// call issues one HTTP request; token may be empty for the anonymous case.
func (e *e2eEnv) call(t *testing.T, method, path, token string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, e.server.URL+path, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("http %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("%s %s content-type = %q", method, path, ct)
	}
	return resp.StatusCode, body
}

func decode[T any](t *testing.T, body []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode %T: %v (body %q)", out, err, body)
	}
	return out
}

func assertStatus(t *testing.T, status int, body []byte, want int) {
	t.Helper()
	if status != want {
		t.Fatalf("status = %d, want %d (body %q)", status, want, body)
	}
}

func wantEnvelope(t *testing.T, status int, body []byte, want int, wantCode string) {
	t.Helper()
	assertStatus(t, status, body, want)
	env := decode[httputil.ErrorEnvelope](t, body)
	if env.Code != wantCode {
		t.Fatalf("error code = %q, want %q (body %q)", env.Code, wantCode, body)
	}
}

func scopeIDs(body knowledge.ScopesResponse) map[string]knowledge.Scope {
	out := make(map[string]knowledge.Scope, len(body.Scopes))
	for _, scope := range body.Scopes {
		out[scope.ID] = scope
	}
	return out
}

func TestKnowledgeAPIEndToEnd(t *testing.T) {
	env := newE2E(t)
	base := knowledge.RoutePrefix

	t.Run("anonymous is rejected by the Entry/api bearer chain", func(t *testing.T) {
		status, body := env.call(t, http.MethodGet, base+"/scopes", "")
		wantEnvelope(t, status, body, http.StatusUnauthorized, httputil.CodeUnauthenticated)
	})

	t.Run("L1 scopes list is complete and reindex-capable", func(t *testing.T) {
		status, body := env.call(t, http.MethodGet, base+"/scopes", "admin-token")
		assertStatus(t, status, body, http.StatusOK)
		scopes := scopeIDs(decode[knowledge.ScopesResponse](t, body))
		for _, id := range []string{
			"human:h1", "human:h2", "team:alpha", "team:beta",
			"agent:w1", "agent:w2", "project:p1", "project:p2",
		} {
			if _, ok := scopes[id]; !ok {
				t.Fatalf("L1 scopes missing %q: %v", id, scopes)
			}
		}
		hasReindex := false
		for _, cap := range scopes["team:alpha"].Capabilities {
			if cap == "reindex" {
				hasReindex = true
			}
		}
		if !hasReindex {
			t.Fatalf("L1 team scope must advertise reindex: %+v", scopes["team:alpha"])
		}
	})

	t.Run("L2 scope filter: own human + accessible team/project only", func(t *testing.T) {
		status, body := env.call(t, http.MethodGet, base+"/scopes", "h1-token")
		assertStatus(t, status, body, http.StatusOK)
		scopes := scopeIDs(decode[knowledge.ScopesResponse](t, body))
		for _, id := range []string{"human:h1", "team:alpha", "project:p1"} {
			if _, ok := scopes[id]; !ok {
				t.Fatalf("L2 scopes missing %q: %v", id, scopes)
			}
		}
		for _, id := range []string{"human:h2", "team:beta", "agent:w1", "project:p2"} {
			if _, ok := scopes[id]; ok {
				t.Fatalf("L2 scopes leaked %q: %v", id, scopes)
			}
		}
	})

	t.Run("team graph never contains human private nodes for any caller", func(t *testing.T) {
		for _, token := range []string{"admin-token", "h1-token"} {
			status, body := env.call(t, http.MethodGet, base+"/team:alpha/graph", token)
			assertStatus(t, status, body, http.StatusOK)
			graph := decode[knowledge.GraphResponse](t, body)
			if graph.Depth != 2 || len(graph.Nodes) != 3 || len(graph.Edges) != 2 {
				t.Fatalf("%s team graph = depth %d / %d nodes / %d edges, want 2/3/2",
					token, graph.Depth, len(graph.Nodes), len(graph.Edges))
			}
			for _, node := range graph.Nodes {
				if strings.HasPrefix(node.Scope, "human:") || node.ID == "n-a-leak" {
					t.Fatalf("%s team graph leaked human node %+v", token, node)
				}
			}
			for _, edge := range graph.Edges {
				if edge.Source == "n-a-leak" || edge.Target == "n-a-leak" {
					t.Fatalf("%s team graph leaked edge %+v", token, edge)
				}
			}
		}
	})

	t.Run("tree and content scope isolation", func(t *testing.T) {
		status, body := env.call(t, http.MethodGet, base+"/human:h1/tree", "h1-token")
		assertStatus(t, status, body, http.StatusOK)
		tree := decode[knowledge.TreeResponse](t, body)
		if len(tree.Nodes) != 2 {
			t.Fatalf("h1 human tree = %d nodes, want 2", len(tree.Nodes))
		}
		status, body = env.call(t, http.MethodGet, base+"/human:h2/tree", "h1-token")
		wantEnvelope(t, status, body, http.StatusNotFound, httputil.CodeNotFound)

		status, body = env.call(t, http.MethodGet, base+"/human:h1/content?path=humans/h1/memory/profile.md", "h1-token")
		assertStatus(t, status, body, http.StatusOK)
		content := decode[knowledge.ContentResponse](t, body)
		if content.Content == "" || content.Revision != "r7" || content.ContentRef == nil || content.ContentRef.Kind != "pc" {
			t.Fatalf("content = %+v", content)
		}
		status, body = env.call(t, http.MethodGet, base+"/team:alpha/content?path=teams/alpha/memory-digest/h1/private.md", "h1-token")
		wantEnvelope(t, status, body, http.StatusNotFound, httputil.CodeNotFound)
	})

	t.Run("agent scope is private to its worker and ops-readable by the team leader", func(t *testing.T) {
		status, body := env.call(t, http.MethodGet, base+"/agent:w1/graph", "worker-w1-token")
		assertStatus(t, status, body, http.StatusOK)
		graph := decode[knowledge.GraphResponse](t, body)
		if len(graph.Nodes) != 1 || graph.Nodes[0].Scope != "agent:w1" {
			t.Fatalf("worker graph = %+v", graph.Nodes)
		}
		status, body = env.call(t, http.MethodGet, base+"/agent:w2/graph", "worker-w1-token")
		wantEnvelope(t, status, body, http.StatusNotFound, httputil.CodeNotFound)
		status, body = env.call(t, http.MethodGet, base+"/agent:w1/graph", "h1-token")
		wantEnvelope(t, status, body, http.StatusNotFound, httputil.CodeNotFound)
		status, body = env.call(t, http.MethodGet, base+"/agent:w1/graph", "leader-token")
		assertStatus(t, status, body, http.StatusOK)
	})

	t.Run("search hybrid degrades on a vector-less backend", func(t *testing.T) {
		status, body := env.call(t, http.MethodGet, base+"/human:h1/search?q=private&mode=hybrid", "h1-token")
		assertStatus(t, status, body, http.StatusOK)
		search := decode[knowledge.SearchResponse](t, body)
		if !search.Degraded || len(search.Hits) != 1 {
			t.Fatalf("hybrid search = %+v, want 1 hit and degraded=true", search)
		}
		status, body = env.call(t, http.MethodGet, base+"/team:alpha/search?q=private", "h1-token")
		assertStatus(t, status, body, http.StatusOK)
		search = decode[knowledge.SearchResponse](t, body)
		if len(search.Hits) != 0 {
			t.Fatalf("team search leaked human content: %+v", search.Hits)
		}
	})

	t.Run("reindex is L1-only and idempotent", func(t *testing.T) {
		status, body := env.call(t, http.MethodPost, base+"/team:alpha/reindex", "admin-token")
		assertStatus(t, status, body, http.StatusOK)
		first := decode[knowledge.ReindexResponse](t, body)
		if first.Status != "indexed" || first.Version == "" || first.Nodes != 3 || first.Edges != 2 {
			t.Fatalf("first reindex = %+v", first)
		}
		status, body = env.call(t, http.MethodPost, base+"/team:alpha/reindex", "admin-token")
		assertStatus(t, status, body, http.StatusOK)
		second := decode[knowledge.ReindexResponse](t, body)
		if second.Version != first.Version || second.Changed {
			t.Fatalf("reindex not idempotent: first=%+v second=%+v", first, second)
		}
		status, body = env.call(t, http.MethodPost, base+"/team:alpha/reindex", "h1-token")
		wantEnvelope(t, status, body, http.StatusForbidden, httputil.CodeForbidden)
	})

	t.Run("contract errors keep the frozen envelope", func(t *testing.T) {
		status, body := env.call(t, http.MethodGet, base+"/bogus/tree", "admin-token")
		wantEnvelope(t, status, body, http.StatusBadRequest, httputil.CodeInvalidRequest)
		status, body = env.call(t, http.MethodGet, base+"/team:nope/graph", "admin-token")
		wantEnvelope(t, status, body, http.StatusNotFound, httputil.CodeNotFound)
		status, body = env.call(t, http.MethodGet, base+"/team:alpha/graph?depth=9", "admin-token")
		wantEnvelope(t, status, body, http.StatusBadRequest, httputil.CodeInvalidRequest)
	})
}

// TestKnowledgeUnwiredBackendEndToEnd proves the honest not-wired mode: the
// deployment can mount the six routes over UnwiredSource and every call is a
// clean 503 upstream_unavailable instead of an empty fake graph.
func TestKnowledgeUnwiredBackendEndToEnd(t *testing.T) {
	handler := &knowledge.Handler{
		Source: knowledge.NewUnwiredSource("PC indexer pending"),
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	api := httpapi.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	authed := identity.Middleware(identity.NewCache(&fakeReviewer{identities: map[string]*identity.Identity{
		"admin-token": {Role: identity.RoleAdmin, Username: "admin"},
	}}))
	api.Mount("GET "+knowledge.RoutePrefix+"/scopes", authed(handler.ScopesHTTP()))
	api.Mount("POST "+knowledge.RoutePrefix+"/{scope}/reindex", authed(handler.ReindexHTTP()))
	server := httptest.NewServer(api.Handler())
	defer server.Close()

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, knowledge.RoutePrefix + "/scopes"},
		{http.MethodPost, knowledge.RoutePrefix + "/team:alpha/reindex"},
	} {
		req, err := http.NewRequest(route.method, server.URL+route.path, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer admin-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("http: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		wantEnvelope(t, resp.StatusCode, body, http.StatusServiceUnavailable, httputil.CodeUpstreamUnavailable)
	}
}
