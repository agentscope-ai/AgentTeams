package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// db_source_test.go covers the ops-schema read path: scope catalog,
// tree pagination/group filter, graph BFS depth + kind filter + team
// invariant, live content fetch (agent object storage / PC artifact
// detail), keyword search scoring, and Reindex delegation.

// Exact SQL strings DBSource issues (byte-identical to db_source.go).
const (
	scopesUnion = `SELECT anchor_type, anchor_id FROM pc_anchors
UNION
SELECT anchor_type, anchor_id FROM knowledge_nodes`
	countAnchors = `SELECT COUNT(*) FROM pc_anchors WHERE anchor_type=? AND anchor_id=?`
	countNodes   = `SELECT COUNT(*) FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=?`
	maxUpdatedAt = `SELECT MAX(updated_at) FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=?`
)

// scopeExists seeds the three scopeInfo queries so scopeForRead succeeds.
func scopeExists(mock sqlmock.Sqlmock, kind, owner string, indexed int) {
	mock.ExpectQuery(countAnchors).WithArgs(kind, owner).
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(0))
	mock.ExpectQuery(countNodes).WithArgs(kind, owner).
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(indexed))
	mock.ExpectQuery(maxUpdatedAt).WithArgs(kind, owner).
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))
}

var nodeCols = []string{"node_id", "kind", "path", "title", "version", "meta", "updated_at"}

func TestDBSourceScopes(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())

	union := sqlmock.NewRows([]string{"anchor_type", "anchor_id"}).AddRow("agent", "w1")
	mock.ExpectQuery(scopesUnion).WillReturnRows(union)
	maxAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	mock.ExpectQuery(maxUpdatedAt).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(maxAt))

	got, err := src.Scopes(context.Background())
	if err != nil {
		t.Fatalf("Scopes: %v", err)
	}
	if len(got) != 1 || got[0].ID != "agent:w1" || got[0].Kind != ScopeAgent || got[0].Owner != "w1" {
		t.Fatalf("scopes = %+v", got)
	}
	if !got[0].IndexedAt.Equal(maxAt) {
		t.Errorf("IndexedAt = %v, want %v", got[0].IndexedAt, maxAt)
	}
	if src.Name() != "db" {
		t.Errorf("Name = %q", src.Name())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceScopeNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	ctx := context.Background()

	// malformed scope id: no SQL at all
	if _, ok, err := src.Scope(ctx, "bogus"); err != ErrScopeNotFound || ok {
		t.Fatalf("Scope(bogus) = ok=%v err=%v, want ErrScopeNotFound", ok, err)
	}

	// known shape, unknown anchor: both counts zero => not found
	mock.ExpectQuery(countAnchors).WithArgs("agent", "ghost").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(0))
	mock.ExpectQuery(countNodes).WithArgs("agent", "ghost").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(0))
	info, ok, err := src.Scope(ctx, "agent:ghost")
	if err != nil || ok || info.ID != "" {
		t.Fatalf("Scope(agent:ghost) = %+v ok=%v err=%v, want not found", info, ok, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceScopeRegisteredButEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	mock.ExpectQuery(countAnchors).WithArgs("project", "p1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(1))
	mock.ExpectQuery(countNodes).WithArgs("project", "p1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(0))
	mock.ExpectQuery(maxUpdatedAt).WithArgs("project", "p1").
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))
	info, ok, err := src.Scope(context.Background(), "project:p1")
	if err != nil || !ok {
		t.Fatalf("Scope(project:p1) = %+v ok=%v err=%v, want registered scope", info, ok, err)
	}
	if !info.IndexedAt.IsZero() {
		t.Errorf("IndexedAt = %v, want zero (nothing indexed yet)", info.IndexedAt)
	}
}

// nodeRow builds one knowledge_nodes test row.
func nodeRow(id, kind, path, title, meta string, updatedAt time.Time) []any {
	return []any{id, kind, path, title, int64(0), meta, updatedAt}
}

func TestDBSourceTreePagination(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	ctx := context.Background()
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	mockMeta := `{"group":"memory","node_scope":"agent:w1","origin_agent":"w1"}`

	scopeExists(mock, "agent", "w1", 202)
	rows := sqlmock.NewRows(nodeCols)
	for i := 0; i < 201; i++ {
		p := fmt.Sprintf("memory/row%03d.md", i)
		rows.AddRow(p, "memory", p, "T", int64(0), mockMeta, updatedAt)
	}
	digestMeta := `{"group":"digest","node_scope":"agent:w1","origin_agent":"w1"}`
	rows.AddRow("digest/w.md", "digest", "digest/w.md", "W", int64(0), digestMeta, updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(rows)

	page, err := src.Tree(ctx, "agent:w1", "", "")
	if err != nil {
		t.Fatalf("Tree page 1: %v", err)
	}
	if len(page.Nodes) != TreePageSize {
		t.Fatalf("page 1 size = %d, want %d", len(page.Nodes), TreePageSize)
	}
	if page.Nodes[0].Path != "digest/w.md" || page.Nodes[1].Path != "memory/row000.md" {
		t.Errorf("page 1 order: %q %q", page.Nodes[0].Path, page.Nodes[1].Path)
	}
	if page.NextCursor == "" {
		t.Fatal("page 1 must carry a next cursor")
	}

	// page two needs a fresh scope lookup plus node rows
	scopeExists(mock, "agent", "w1", 202)
	rows2 := sqlmock.NewRows(nodeCols)
	for i := 0; i < 201; i++ {
		p := fmt.Sprintf("memory/row%03d.md", i)
		rows2.AddRow(p, "memory", p, "T", int64(0), mockMeta, updatedAt)
	}
	rows2.AddRow("digest/w.md", "digest", "digest/w.md", "W", int64(0), digestMeta, updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(rows2)

	page2, err := src.Tree(ctx, "agent:w1", "", page.NextCursor)
	if err != nil {
		t.Fatalf("Tree page 2: %v", err)
	}
	if len(page2.Nodes) != 2 || page2.Nodes[0].Path != "memory/row199.md" || page2.Nodes[1].Path != "memory/row200.md" {
		t.Fatalf("page 2 = %v", page2.Nodes)
	}
	if page2.NextCursor != "" {
		t.Errorf("page 2 NextCursor = %q, want empty", page2.NextCursor)
	}

	// group filter: only the digest node
	scopeExists(mock, "agent", "w1", 202)
	rows3 := sqlmock.NewRows(nodeCols)
	for i := 0; i < 201; i++ {
		p := fmt.Sprintf("memory/row%03d.md", i)
		rows3.AddRow(p, "memory", p, "T", int64(0), mockMeta, updatedAt)
	}
	rows3.AddRow("digest/w.md", "digest", "digest/w.md", "W", int64(0), digestMeta, updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(rows3)
	filt, err := src.Tree(ctx, "agent:w1", "digest", "")
	if err != nil {
		t.Fatalf("Tree group filter: %v", err)
	}
	if len(filt.Nodes) != 1 || filt.Nodes[0].Path != "digest/w.md" {
		t.Fatalf("group-filtered tree = %v", filt.Nodes)
	}

	// malformed cursor: rejected before any SQL
	if _, err := src.Tree(ctx, "agent:w1", "", "!!!"); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("Tree malformed cursor = %v, want ErrInvalidCursor", err)
	}

	// offset beyond the projection length
	scopeExists(mock, "agent", "w1", 1)
	small := sqlmock.NewRows(nodeCols)
	small.AddRow("memory/a.md", "memory", "memory/a.md", "A", int64(0), mockMeta, updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(small)
	if _, err := src.Tree(ctx, "agent:w1", "", encodeCursor(5000)); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("Tree far cursor = %v, want ErrInvalidCursor", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceGraphDepthAndKinds(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	ctx := context.Background()
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	metaOf := func(nodeScope, g string) string {
		return `{"node_scope":"` + nodeScope + `","group":"` + g + `","origin_agent":"w1"}`
	}

	seed := func() {
		scopeExists(mock, "agent", "w1", 3)
		nodes := sqlmock.NewRows(nodeCols)
		nodes.AddRow("memory/n1.md", "memory", "memory/n1.md", "N1", int64(0), metaOf("agent:w1", "memory"), updatedAt)
		nodes.AddRow("memory/n2.md", "memory", "memory/n2.md", "N2", int64(0), metaOf("agent:w1", "memory"), updatedAt)
		nodes.AddRow("digest/n3.md", "digest", "digest/n3.md", "N3", int64(0), metaOf("agent:w1", "digest"), updatedAt)
		mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(nodes)
		edges := sqlmock.NewRows([]string{"src_id", "dst_id", "kind"})
		edges.AddRow("memory/n1.md", "memory/n2.md", "source")
		edges.AddRow("memory/n2.md", "digest/n3.md", "wikilink")
		mock.ExpectQuery(selEdges).WithArgs("agent", "w1").WillReturnRows(edges)
	}

	// depth=0 means default (2): full chain visible
	seed()
	gd, err := src.Graph(ctx, "agent:w1", 0, nil)
	if err != nil {
		t.Fatalf("Graph default depth: %v", err)
	}
	if len(gd.Nodes) != 3 || len(gd.Edges) != 2 {
		t.Fatalf("Graph depth-2 = %d nodes / %d edges", len(gd.Nodes), len(gd.Edges))
	}

	// depth=1 cuts the chain at n2
	seed()
	gd1, err := src.Graph(ctx, "agent:w1", 1, nil)
	if err != nil {
		t.Fatalf("Graph depth 1: %v", err)
	}
	if len(gd1.Nodes) != 2 || len(gd1.Edges) != 1 {
		t.Fatalf("Graph depth-1 = %d nodes / %d edges, want 2/1", len(gd1.Nodes), len(gd1.Edges))
	}

	// kinds=memory drops the digest node and its edge
	seed()
	gd2, err := src.Graph(ctx, "agent:w1", 2, []string{KindMemory})
	if err != nil {
		t.Fatalf("Graph kinds: %v", err)
	}
	if len(gd2.Nodes) != 2 || len(gd2.Edges) != 1 {
		t.Fatalf("Graph kinds-filter = %d nodes / %d edges, want 2/1", len(gd2.Nodes), len(gd2.Edges))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceGraphTeamInvariant(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	ctx := context.Background()
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	mock.ExpectQuery(countAnchors).WithArgs("team", "t1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(1))
	mock.ExpectQuery(countNodes).WithArgs("team", "t1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(3))
	mock.ExpectQuery(maxUpdatedAt).WithArgs("team", "t1").
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))
	nodes := sqlmock.NewRows(nodeCols)
	nodes.AddRow("team/a.md", "memory", "team/a.md", "A", int64(0), `{"node_scope":"team:t1","group":"g","origin_agent":"w1"}`, updatedAt)
	nodes.AddRow("human/alice.md", "memory", "human/alice.md", "H", int64(0), `{"node_scope":"human:alice","group":"g","origin_agent":"alice"}`, updatedAt)
	nodes.AddRow("team/b.md", "memory", "team/b.md", "B", int64(0), `{"node_scope":"team:t1","group":"g","origin_agent":"w2"}`, updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("team", "t1").WillReturnRows(nodes)
	edges := sqlmock.NewRows([]string{"src_id", "dst_id", "kind"})
	edges.AddRow("team/a.md", "human/alice.md", "wikilink")
	edges.AddRow("team/a.md", "team/b.md", "source")
	mock.ExpectQuery(selEdges).WithArgs("team", "t1").WillReturnRows(edges)

	gd, err := src.Graph(ctx, "team:t1", 2, nil)
	if err != nil {
		t.Fatalf("Graph team scope: %v", err)
	}
	if len(gd.Nodes) != 2 || len(gd.Edges) != 1 {
		t.Fatalf("team Graph = %d nodes / %d edges, want 2/1 (human row + its edge dropped)", len(gd.Nodes), len(gd.Edges))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceGraphExcludesTreeOnlyNodesButKeepsVirtualRoots(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	ctx := context.Background()
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	scopeExists(mock, "agent", "w1", 4)
	nodes := sqlmock.NewRows(nodeCols)
	nodes.AddRow("memory/n1.md", "memory", "memory/n1.md", "N1", int64(0),
		`{"node_scope":"agent:w1","group":"memory","origin_agent":"w1","graph_source":"reme-graph-snapshot"}`, updatedAt)
	nodes.AddRow("memory/tree-only.md", "memory", "memory/tree-only.md", "Tree Only", int64(0),
		`{"node_scope":"agent:w1","group":"memory","origin_agent":"w1","graph_source":"reme-graph-snapshot","graph_exclude":true}`, updatedAt)
	nodes.AddRow("virtual:wiki", "digest", "digest/wiki", "wiki", int64(0),
		`{"node_scope":"agent:w1","group":"digest","origin_agent":"w1","graph_source":"reme-graph-snapshot","virtual":true,"not_indexed":true}`, updatedAt)
	nodes.AddRow("digest/wiki/a.md", "digest", "digest/wiki/a.md", "A", int64(0),
		`{"node_scope":"agent:w1","group":"digest","origin_agent":"w1","graph_source":"reme-graph-snapshot"}`, updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(nodes)
	edges := sqlmock.NewRows([]string{"src_id", "dst_id", "kind"})
	edges.AddRow("virtual:wiki", "memory/n1.md", "contains")
	edges.AddRow("memory/tree-only.md", "memory/n1.md", "wikilink")
	edges.AddRow("memory/n1.md", "digest/wiki/a.md", "wikilink")
	mock.ExpectQuery(selEdges).WithArgs("agent", "w1").WillReturnRows(edges)

	gd, err := src.Graph(ctx, "agent:w1", 2, nil)
	if err != nil {
		t.Fatalf("Graph: %v", err)
	}
	ids := map[string]bool{}
	for _, node := range gd.Nodes {
		ids[node.ID] = true
	}
	if len(gd.Nodes) != 3 || !ids["virtual:wiki"] || !ids["memory/n1.md"] || !ids["digest/wiki/a.md"] {
		t.Fatalf("graph nodes = %v, want virtual + 2 snapshot files", ids)
	}
	if ids["memory/tree-only.md"] {
		t.Fatal("tree-only node leaked into graph")
	}
	if len(gd.Edges) != 2 {
		t.Fatalf("graph edges = %v, want 2 (tree-only edge dropped)", gd.Edges)
	}
	for _, edge := range gd.Edges {
		if edge.Source == "memory/tree-only.md" || edge.Target == "memory/tree-only.md" {
			t.Fatalf("tree-only edge leaked: %v", edge)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceTreeAndSearchOmitVirtualCategoryNodes(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	ctx := context.Background()
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	rowsFor := func() *sqlmock.Rows {
		rows := sqlmock.NewRows(nodeCols)
		rows.AddRow("virtual:wiki", "digest", "digest/wiki", "wiki", int64(0),
			`{"node_scope":"agent:w1","group":"digest","origin_agent":"w1","graph_source":"reme-graph-snapshot","virtual":true,"not_indexed":true}`, updatedAt)
		rows.AddRow("digest/wiki/a.md", "digest", "digest/wiki/a.md", "A", int64(0),
			`{"node_scope":"agent:w1","group":"digest","origin_agent":"w1","graph_source":"reme-graph-snapshot"}`, updatedAt)
		return rows
	}
	scopeExists(mock, "agent", "w1", 2)
	mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(rowsFor())
	page, err := src.Tree(ctx, "agent:w1", "", "")
	if err != nil {
		t.Fatalf("Tree: %v", err)
	}
	if len(page.Nodes) != 1 || page.Nodes[0].ID != "digest/wiki/a.md" {
		t.Fatalf("tree nodes = %+v, want only the file node", page.Nodes)
	}

	scopeExists(mock, "agent", "w1", 2)
	mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(rowsFor())
	res, err := src.Search(ctx, "agent:w1", "wiki", "keyword")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Node.ID != "digest/wiki/a.md" {
		t.Fatalf("search hits = %+v, want only the file node", res.Hits)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceContentAgent(t *testing.T) {
	db, mock := newMockDB(t)
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	mock.ExpectQuery(countAnchors).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(0))
	mock.ExpectQuery(countNodes).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(1))
	mock.ExpectQuery(maxUpdatedAt).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))
	nodes := sqlmock.NewRows(nodeCols)
	meta := `{"uri":"s3://bkt/agents/w1/memory/draft.md","sha256":"abc","node_scope":"agent:w1","group":"memory","origin_agent":"w1","snippet":"Draft"}`
	nodes.AddRow("memory/draft.md", "memory", "memory/draft.md", "Draft", int64(0), meta, updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(nodes)

	body := "# Draft\nbody\n"
	ix := &Indexer{
		Objects: &fakeObjectStore{
			objects: []S3Object{{Key: "agents/w1/memory/draft.md", Size: int64(len(body))}},
			bodies:  map[string]string{"agents/w1/memory/draft.md": body},
		},
		Bucket: "bkt",
		Log:    testLog(),
	}
	src := NewDBSource(db, ix, testLog())

	node, err := src.Content(context.Background(), "agent:w1", "memory/draft.md")
	if err != nil {
		t.Fatalf("Content: %v", err)
	}
	if node.Content != body || node.ContentType != "text/markdown" {
		t.Errorf("Content = %q type=%q", node.Content, node.ContentType)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceContentNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	mock.ExpectQuery(countAnchors).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(0))
	mock.ExpectQuery(countNodes).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(1))
	mock.ExpectQuery(maxUpdatedAt).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))
	nodes := sqlmock.NewRows(nodeCols)
	nodes.AddRow("memory/draft.md", "memory", "memory/draft.md", "Draft", int64(0), "{}", updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(nodes)
	src := NewDBSource(db, nil, testLog())

	if _, err := src.Content(context.Background(), "agent:w1", "nope.md"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("Content = %v, want ErrNodeNotFound", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceContentAgentUnwired(t *testing.T) {
	db, mock := newMockDB(t)
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	mock.ExpectQuery(countAnchors).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(0))
	mock.ExpectQuery(countNodes).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(1))
	mock.ExpectQuery(maxUpdatedAt).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))
	nodes := sqlmock.NewRows(nodeCols)
	nodes.AddRow("memory/draft.md", "memory", "memory/draft.md", "Draft", int64(0), "{}", updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(nodes)
	ix := &Indexer{Log: testLog()} // Objects nil
	src := NewDBSource(db, ix, testLog())

	if _, err := src.Content(context.Background(), "agent:w1", "memory/draft.md"); !errors.Is(err, ErrBackendNotWired) {
		t.Fatalf("Content = %v, want ErrBackendNotWired", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceContentPC(t *testing.T) {
	db, mock := newMockDB(t)
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	mock.ExpectQuery(countAnchors).WithArgs("project", "p1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(1))
	mock.ExpectQuery(countNodes).WithArgs("project", "p1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(2))
	mock.ExpectQuery(maxUpdatedAt).WithArgs("project", "p1").
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))
	nodes := sqlmock.NewRows(nodeCols)
	pcMeta1 := `{"pc_scope_id":"pc-p1","family":"profile","artifact_id":"p-1","revision":1,"node_scope":"project:p1","group":"profile"}`
	pcMeta2 := `{"pc_scope_id":"pc-p1","family":"prompt","artifact_id":"t-1","revision":1,"node_scope":"project:p1","group":"prompt"}`
	nodes.AddRow("profile/p-1", "profile", "profile/p-1", "P1", int64(1), pcMeta1, updatedAt)
	nodes.AddRow("prompt/t-1", "document", "prompt/t-1", "T1", int64(1), pcMeta2, updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("project", "p1").WillReturnRows(nodes)

	jsonItem := pcArtifactItem{Content: json.RawMessage(`{"a":1}`)}
	strItem := pcArtifactItem{Content: json.RawMessage(`"plain text body"`)}
	probe := &fakePCProbe{items: map[string]*pcArtifactItem{
		"profile/p-1": &jsonItem,
		"prompt/t-1":  &strItem,
	}}
	ix := &Indexer{DB: db, PC: probe, Log: testLog()}
	src := NewDBSource(db, ix, testLog())
	// Reads on a stale scope schedule a background reindex; mark the test
	// scope fresh so the sqlmock expectations remain owned by the test.
	src.recordIndexed("project:p1")
	ctx := context.Background()

	n1, err := src.Content(ctx, "project:p1", "profile/p-1")
	if err != nil {
		t.Fatalf("Content pc json: %v", err)
	}
	if n1.Content != `{"a":1}` || n1.ContentType != "application/json" {
		t.Errorf("json artifact body = %q type=%q", n1.Content, n1.ContentType)
	}

	// second Content() call performs a fresh scope lookup plus a
	// fresh node-row load
	scopeExists(mock, "project", "p1", 2)
	nodes2 := sqlmock.NewRows(nodeCols)
	nodes2.AddRow("profile/p-1", "profile", "profile/p-1", "P1", int64(1), pcMeta1, updatedAt)
	nodes2.AddRow("prompt/t-1", "document", "prompt/t-1", "T1", int64(1), pcMeta2, updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("project", "p1").WillReturnRows(nodes2)
	n2, err := src.Content(ctx, "project:p1", "prompt/t-1")
	if err != nil {
		t.Fatalf("Content pc string: %v", err)
	}
	if n2.Content != "plain text body" || n2.ContentType != "text/plain" {
		t.Errorf("string artifact body = %q type=%q", n2.Content, n2.ContentType)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceContentPCUnwired(t *testing.T) {
	db, mock := newMockDB(t)
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	mock.ExpectQuery(countAnchors).WithArgs("project", "p1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(1))
	mock.ExpectQuery(countNodes).WithArgs("project", "p1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(1))
	mock.ExpectQuery(maxUpdatedAt).WithArgs("project", "p1").
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))
	nodes := sqlmock.NewRows(nodeCols)
	pcMeta := `{"pc_scope_id":"pc-p1","family":"profile","artifact_id":"p-1","node_scope":"project:p1","group":"profile"}`
	nodes.AddRow("profile/p-1", "profile", "profile/p-1", "P1", int64(1), pcMeta, updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("project", "p1").WillReturnRows(nodes)
	ix := &Indexer{DB: db, Log: testLog()} // PC nil
	src := NewDBSource(db, ix, testLog())
	// See TestDBSourceContentPC: keep the sqlmock usage single-goroutine.
	src.recordIndexed("project:p1")

	if _, err := src.Content(context.Background(), "project:p1", "profile/p-1"); !errors.Is(err, ErrBackendNotWired) {
		t.Fatalf("Content = %v, want ErrBackendNotWired", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceSearch(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	ctx := context.Background()
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)

	seed := func() {
		scopeExists(mock, "agent", "w1", 3)
		nodes := sqlmock.NewRows(nodeCols)
		nodes.AddRow("digest/deploy.md", "digest", "digest/deploy.md", "Deploy Guide", int64(0), `{"node_scope":"agent:w1","group":"digest","origin_agent":"w1","snippet":"step one two"}`, updatedAt)
		nodes.AddRow("memory/guide.md", "memory", "memory/guide.md", "Guide Two", int64(0), `{"node_scope":"agent:w1","group":"memory","origin_agent":"w1"}`, updatedAt)
		nodes.AddRow("memory/other.md", "memory", "memory/other.md", "Other", int64(0), `{"node_scope":"agent:w1","group":"memory","origin_agent":"w1","snippet":"guide steps"}`, updatedAt)
		mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(nodes)
	}

	seed()
	res, err := src.Search(ctx, "agent:w1", "guide", "keyword")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if res.Degraded {
		t.Error("keyword mode must not report degraded")
	}
	if len(res.Hits) != 3 {
		t.Fatalf("hits = %d, want 3", len(res.Hits))
	}
	// score order: label(2)+path(1) > label(2) > snippet(0.5)
	if res.Hits[0].Node.Path != "memory/guide.md" || res.Hits[0].Score != 3 {
		t.Errorf("hit 0 = %+v score %v", res.Hits[0].Node.Path, res.Hits[0].Score)
	}
	if res.Hits[1].Node.Path != "digest/deploy.md" || res.Hits[1].Score != 2 {
		t.Errorf("hit 1 = %+v score %v", res.Hits[1].Node.Path, res.Hits[1].Score)
	}
	if res.Hits[2].Node.Path != "memory/other.md" || res.Hits[2].Score != 0.5 {
		t.Errorf("hit 2 = %+v score %v", res.Hits[2].Node.Path, res.Hits[2].Score)
	}
	if res.Hits[1].Snippet != "step one two" {
		t.Errorf("snippet = %q, want the indexed meta snippet", res.Hits[1].Snippet)
	}

	seed()
	hyb, err := src.Search(ctx, "agent:w1", "guide", "hybrid")
	if err != nil {
		t.Fatalf("Search hybrid: %v", err)
	}
	if !hyb.Degraded {
		t.Error("hybrid mode must report degraded=true (no vector index)")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceSearchTeamSkipsHumanRows(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	ctx := context.Background()
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	mock.ExpectQuery(countAnchors).WithArgs("team", "t1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(1))
	mock.ExpectQuery(countNodes).WithArgs("team", "t1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(2))
	mock.ExpectQuery(maxUpdatedAt).WithArgs("team", "t1").
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))
	nodes := sqlmock.NewRows(nodeCols)
	nodes.AddRow("team/a.md", "memory", "team/a.md", "Team Guide", int64(0), `{"node_scope":"team:t1","group":"g","origin_agent":"w1"}`, updatedAt)
	nodes.AddRow("human/alice.md", "memory", "human/alice.md", "Guide Alice", int64(0), `{"node_scope":"human:alice","group":"g","origin_agent":"alice"}`, updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("team", "t1").WillReturnRows(nodes)

	res, err := src.Search(ctx, "team:t1", "guide", "keyword")
	if err != nil {
		t.Fatalf("Search team scope: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Node.Path != "team/a.md" {
		t.Fatalf("team search hits = %v, want only the team node", res.Hits)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceReindexUnwired(t *testing.T) {
	db, _ := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	if _, err := src.Reindex(context.Background(), "agent:w1"); !errors.Is(err, ErrBackendNotWired) {
		t.Fatalf("Reindex = %v, want ErrBackendNotWired", err)
	}
}

func TestDBSourceReindexScopeNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	ix := &Indexer{DB: db, Log: testLog()}
	src := NewDBSource(db, ix, testLog())
	mock.ExpectQuery(countAnchors).WithArgs("agent", "ghost").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(0))
	mock.ExpectQuery(countNodes).WithArgs("agent", "ghost").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(0))
	if _, err := src.Reindex(context.Background(), "agent:ghost"); !errors.Is(err, ErrScopeNotFound) {
		t.Fatalf("Reindex = %v, want ErrScopeNotFound", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestDBSourceReindexDelegates(t *testing.T) {
	db, mock := newMockDB(t)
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

	mock.ExpectQuery(countAnchors).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(0))
	mock.ExpectQuery(countNodes).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(1))
	mock.ExpectQuery(maxUpdatedAt).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"MAX(updated_at)"}).AddRow(nil))
	// Indexer.Reindex: load old projection (empty), then the rebuild tx.
	mock.ExpectQuery(selNodesIdx).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "kind", "path", "title", "version", "meta", "updated_at"}))
	mock.ExpectQuery(selEdges).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"src_id", "dst_id", "kind"}))
	mock.ExpectBegin()
	mock.ExpectExec(delNodes).WithArgs("agent", "w1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(delEdges).WithArgs("agent", "w1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(insNodes).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	res, err := src.Reindex(context.Background(), "agent:w1")
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if !res.Changed || res.Nodes != 1 {
		t.Errorf("result = %+v, want changed with 1 node", res)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// TestDBSourceTreeNullTitleAndVersion guards the d41 baseline rows:
// knowledge_nodes.title and .version are nullable in the schema
// (migrations/ops/0033) and legacy rows carry NULL in both. Scanning
// them into plain string/int64 fails with "converting NULL to
// string is unsupported" and every read route of that scope 500s.
func TestDBSourceTreeNullTitleAndVersion(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	mockMeta := `{"group":"memory","node_scope":"agent:w1","origin_agent":"w1"}`
	scopeExists(mock, "agent", "w1", 1)
	rows := sqlmock.NewRows(nodeCols)
	rows.AddRow("n-1", "memory", "memory/row.md", nil, nil, mockMeta, updatedAt)
	mock.ExpectQuery(selNodesDB).WithArgs("agent", "w1").WillReturnRows(rows)
	page, err := src.Tree(context.Background(), "agent:w1", "", "")
	if err != nil {
		t.Fatalf("Tree over NULL title/version row: %v", err)
	}
	if len(page.Nodes) != 1 {
		t.Fatalf("nodes = %d, want 1", len(page.Nodes))
	}
	if page.Nodes[0].Label != "n-1" {
		t.Errorf("Label = %q, want node-id fallback %q", page.Nodes[0].Label, "n-1")
	}
}
