// e2e_db_test.go serves the six frozen Knowledge routes through the real
// kernel HTTP face (httpapi + identity middleware + envelope) over
// httptest, with a DBSource on sqlmock plus the fake object store / PC
// probe as backends. It proves the W4 production path end to end:
// scopes listing from pc_anchors UNION knowledge_nodes, worker own-scope
// tree, no-existence-leak 404s, the team-scope human-row exclusion at the
// HTTP level, registered-but-empty scopes, and L1-only reindex.
//
// SQL note: every HTTP read route resolves the scope twice - the handler
// lookupScope calls Source.Scope, and the source method re-runs
// scopeForRead internally. Tests therefore seed two scopeInfo rounds
// (countAnchors + countNodes + maxUpdatedAt each) and match
// expectations in any order.
package knowledge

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
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httpapi"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

// dbE2EReviewer stands in for the controller token-review exchange.
type dbE2EReviewer struct {
	identities map[string]*identity.Identity
}

func (f *dbE2EReviewer) TokenReview(_ context.Context, token string) (*identity.Identity, error) {
	id, ok := f.identities[token]
	if !ok {
		return nil, errors.New("token rejected by fake controller")
	}
	cloned := *id
	return &cloned, nil
}

type dbE2EEnv struct{ server *httptest.Server }

func newDBE2E(t *testing.T, src Source) *dbE2EEnv {
	t.Helper()
	handler := &Handler{Source: src, Log: testLog()}
	reviewer := &dbE2EReviewer{identities: map[string]*identity.Identity{
		"admin-token":     {Role: identity.RoleAdmin, Username: "admin"},
		"h1-token":        {Role: identity.RoleHuman, HumanPermissionLevel: 2, Username: "h1", MatrixUserID: "@h1:test", Teams: []string{"alpha"}},
		"h2-token":        {Role: identity.RoleHuman, HumanPermissionLevel: 2, Username: "h2", MatrixUserID: "@h2:test", Teams: []string{"beta"}},
		"worker-w1-token": {Role: identity.RoleWorker, Username: "w1", WorkerName: "w1", Team: "alpha"},
	}}
	api := httpapi.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	authed := identity.Middleware(identity.NewCache(reviewer))
	api.Mount("GET "+RoutePrefix+"/scopes", authed(handler.ScopesHTTP()))
	api.Mount("GET "+RoutePrefix+"/{scope}/tree", authed(handler.TreeHTTP()))
	api.Mount("GET "+RoutePrefix+"/{scope}/graph", authed(handler.GraphHTTP()))
	api.Mount("GET "+RoutePrefix+"/{scope}/content", authed(handler.ContentHTTP()))
	api.Mount("GET "+RoutePrefix+"/{scope}/search", authed(handler.SearchHTTP()))
	api.Mount("POST "+RoutePrefix+"/{scope}/reindex", authed(handler.ReindexHTTP()))
	server := httptest.NewServer(api.Handler())
	t.Cleanup(server.Close)
	return &dbE2EEnv{server: server}
}

func (e *dbE2EEnv) call(t *testing.T, method, path, token string) (int, []byte) {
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

func dbDecode[T any](t *testing.T, body []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode %T: %v (body %q)", out, err, body)
	}
	return out
}

// seedScopeInfo adds one scopeInfo round (the two COUNTs plus
// MAX(updated_at)). HTTP routes consume two rounds per request: handler
// lookupScope, then the source method's internal scopeForRead.
func seedScopeInfo(mock sqlmock.Sqlmock, kind, owner string, registered, indexed int) {
	mock.ExpectQuery(countAnchors).WithArgs(kind, owner).
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(registered))
	mock.ExpectQuery(countNodes).WithArgs(kind, owner).
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(indexed))
	mock.ExpectQuery(maxUpdatedAt).WithArgs(kind, owner).
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))
}

func TestDBE2EAdminScopes(t *testing.T) {
	db, mock := newMockDB(t)
	// Scopes() issues one MAX(updated_at) per distinct scope key in map
	// iteration order, so expectations match in any order here.
	mock.MatchExpectationsInOrder(false)
	src := NewDBSource(db, nil, testLog())
	union := sqlmock.NewRows([]string{"anchor_type", "anchor_id"})
	union.AddRow("agent", "w1")
	union.AddRow("human", "h1")
	union.AddRow("team", "alpha")
	mock.ExpectQuery(scopesUnion).WillReturnRows(union)
	mock.ExpectQuery(maxUpdatedAt).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))
	mock.ExpectQuery(maxUpdatedAt).WithArgs("human", "h1").
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))
	mock.ExpectQuery(maxUpdatedAt).WithArgs("team", "alpha").
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))

	env := newDBE2E(t, src)
	status, body := env.call(t, http.MethodGet, RoutePrefix+"/scopes", "admin-token")
	if status != http.StatusOK {
		t.Fatalf("admin scopes = %d (body %q)", status, body)
	}
	resp := dbDecode[ScopesResponse](t, body)
	if len(resp.Scopes) != 3 {
		t.Fatalf("scopes = %v, want 3", resp.Scopes)
	}
	ids := map[string]bool{}
	for _, s := range resp.Scopes {
		ids[s.ID] = true
	}
	for _, want := range []string{"agent:w1", "human:h1", "team:alpha"} {
		if !ids[want] {
			t.Errorf("missing scope %q in %v", want, ids)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBE2EWorkerOwnScopeTree(t *testing.T) {
	db, mock := newMockDB(t)
	mock.MatchExpectationsInOrder(false)
	src := NewDBSource(db, nil, testLog())
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	seedScopeInfo(mock, "agent", "w1", 0, 2) // handler lookupScope
	seedScopeInfo(mock, "agent", "w1", 0, 2) // Tree() scopeForRead
	nodes := sqlmock.NewRows(nodeCols)
	m1 := `{"node_scope":"agent:w1","group":"memory","origin_agent":"w1","snippet":"Draft"}`
	m2 := `{"node_scope":"agent:w1","group":"digest","origin_agent":"w1"}`
	nodes.AddRow("memory/draft.md", "memory", "memory/draft.md", "Draft", int64(0), m1, updatedAt)
	nodes.AddRow("digest/deploy.md", "digest", "digest/deploy.md", "Deploy", int64(0), m2, updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(nodes)

	env := newDBE2E(t, src)
	status, body := env.call(t, http.MethodGet, RoutePrefix+"/agent:w1/tree", "worker-w1-token")
	if status != http.StatusOK {
		t.Fatalf("worker tree = %d (body %q)", status, body)
	}
	resp := dbDecode[TreeResponse](t, body)
	if resp.Scope != "agent:w1" || len(resp.Nodes) != 2 {
		t.Fatalf("tree response = %+v", resp)
	}
	if resp.Nodes[0].Path != "digest/deploy.md" || resp.Nodes[1].Path != "memory/draft.md" {
		t.Fatalf("node order = %v %v", resp.Nodes[0].Path, resp.Nodes[1].Path)
	}
	if resp.Nodes[0].OriginAgent != "w1" || resp.Nodes[0].Group != "digest" {
		t.Errorf("meta restore = %+v", resp.Nodes[0])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBE2EWorkerOtherScopeIs404(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	// agent:w2 exists in the DB (rows present) but worker w1 cannot read
	// it: the handler scope lookup runs, then the policy denies with 404
	// so existence never leaks.
	seedScopeInfo(mock, "agent", "w2", 0, 3)

	env := newDBE2E(t, src)
	status, body := env.call(t, http.MethodGet, RoutePrefix+"/agent:w2/tree", "worker-w1-token")
	if status != http.StatusNotFound {
		t.Fatalf("cross-worker tree = %d (body %q)", status, body)
	}
	env404 := dbDecode[httputil.ErrorEnvelope](t, body)
	if env404.Code != httputil.CodeNotFound {
		t.Fatalf("code = %q, want %q", env404.Code, httputil.CodeNotFound)
	}
	if strings.Contains(string(body), "w2") {
		t.Errorf("error body leaks scope owner: %q", body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBE2EHumanCannotReadAgentScope(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	seedScopeInfo(mock, "agent", "w1", 0, 1)
	env := newDBE2E(t, src)
	status, body := env.call(t, http.MethodGet, RoutePrefix+"/agent:w1/tree", "h1-token")
	if status != http.StatusNotFound {
		t.Fatalf("human reading agent scope = %d (body %q)", status, body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBE2ETeamScopeExcludesHumanRows(t *testing.T) {
	db, mock := newMockDB(t)
	mock.MatchExpectationsInOrder(false)
	src := NewDBSource(db, nil, testLog())
	// h1 (team alpha) reads team:alpha: lookup + scopeForRead = two
	// rounds; then h2 (team beta) probes the same scope and gets the
	// no-existence-leak 404 after one lookup round.
	seedScopeInfo(mock, "team", "alpha", 1, 2)
	seedScopeInfo(mock, "team", "alpha", 1, 2)
	seedScopeInfo(mock, "team", "alpha", 1, 2)
	nodes := sqlmock.NewRows(nodeCols)
	nodes.AddRow("shared/plan.md", "memory", "shared/plan.md", "Plan", int64(0), `{"node_scope":"team:alpha","group":"shared","origin_agent":"w1"}`, time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
	nodes.AddRow("private/alice.md", "memory", "private/alice.md", "Alice note", int64(0), `{"node_scope":"human:alice","group":"private","origin_agent":"alice"}`, time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
	mock.ExpectQuery(selNodesDB).WithArgs("team", "alpha").WillReturnRows(nodes)

	env := newDBE2E(t, src)
	status, body := env.call(t, http.MethodGet, RoutePrefix+"/team:alpha/tree", "h1-token")
	if status != http.StatusOK {
		t.Fatalf("team tree for L2 member = %d (body %q)", status, body)
	}
	resp := dbDecode[TreeResponse](t, body)
	if len(resp.Nodes) != 1 || resp.Nodes[0].Path != "shared/plan.md" {
		t.Fatalf("team tree = %v, want only the team-scoped node", resp.Nodes)
	}

	status, body = env.call(t, http.MethodGet, RoutePrefix+"/team:alpha/tree", "h2-token")
	if status != http.StatusNotFound {
		t.Fatalf("foreign-team tree = %d (body %q)", status, body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBE2ERegisteredScopeEmptyTree(t *testing.T) {
	db, mock := newMockDB(t)
	mock.MatchExpectationsInOrder(false)
	src := NewDBSource(db, nil, testLog())
	// human:h1 is registered in pc_anchors but has zero indexed rows:
	// the scope exists, its projection is honestly empty.
	seedScopeInfo(mock, "human", "h1", 1, 0) // handler lookupScope
	seedScopeInfo(mock, "human", "h1", 1, 0) // Tree() scopeForRead
	mock.ExpectQuery(selNodesDB).WithArgs("human", "h1").
		WillReturnRows(sqlmock.NewRows(nodeCols))
	env := newDBE2E(t, src)
	status, body := env.call(t, http.MethodGet, RoutePrefix+"/human:h1/tree", "h1-token")
	if status != http.StatusOK {
		t.Fatalf("own empty tree = %d (body %q)", status, body)
	}
	resp := dbDecode[TreeResponse](t, body)
	if resp.Scope != "human:h1" || len(resp.Nodes) != 0 {
		t.Fatalf("tree = %+v, want zero nodes", resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBE2EReindexAdminOKWorkerForbidden(t *testing.T) {
	db, mock := newMockDB(t)
	mock.MatchExpectationsInOrder(false)
	body := "# Draft\n"
	lastMod := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	key := "agents/w1/memory/draft.md"
	ix := &Indexer{
		DB:      db,
		Objects: &fakeObjectStore{objects: []S3Object{{Key: key, Size: int64(len(body)), LastModified: lastMod}}, bodies: map[string]string{key: body}},
		Bucket:  "bkt",
		Log:     testLog(),
		Now:     func() time.Time { return testNow },
	}
	src := NewDBSource(db, ix, testLog())
	env := newDBE2E(t, src)

	// admin POST /agent:w1/reindex: lookupScope + Reindex scopeForRead =
	// two scope rounds, then the old-projection read and the rewrite tx.
	seedScopeInfo(mock, "agent", "w1", 0, 1)
	seedScopeInfo(mock, "agent", "w1", 0, 1)
	mock.ExpectQuery(selNodesIdx).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "kind", "path", "title", "version", "meta", "updated_at"}))
	mock.ExpectQuery(selEdges).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"src_id", "dst_id", "kind"}))
	mock.ExpectBegin()
	mock.ExpectExec(delNodes).WithArgs("agent", "w1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(delEdges).WithArgs("agent", "w1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(insNodes).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	status, rbody := env.call(t, http.MethodPost, RoutePrefix+"/agent:w1/reindex", "admin-token")
	if status != http.StatusOK {
		t.Fatalf("admin reindex = %d (body %q)", status, rbody)
	}
	res := dbDecode[ReindexResponse](t, rbody)
	if res.Status != "indexed" || res.Nodes != 1 || !res.Changed || res.Version == "" {
		t.Fatalf("reindex response = %+v", res)
	}

	// worker w1 on the same scope: lookupScope runs, then the L1-only
	// reindex policy answers 403 before any reindex SQL.
	seedScopeInfo(mock, "agent", "w1", 1, 1)
	status, rbody = env.call(t, http.MethodPost, RoutePrefix+"/agent:w1/reindex", "worker-w1-token")
	if status != http.StatusForbidden {
		t.Fatalf("worker reindex = %d (body %q)", status, rbody)
	}
	env403 := dbDecode[httputil.ErrorEnvelope](t, rbody)
	if env403.Code != httputil.CodeForbidden {
		t.Fatalf("code = %q, want %q", env403.Code, httputil.CodeForbidden)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}
