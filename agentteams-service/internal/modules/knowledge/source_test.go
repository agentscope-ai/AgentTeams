package knowledge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

const fixturePath = "testdata/fixture.json"

func loadFixtureSource(t *testing.T) *MemorySource {
	t.Helper()
	source := NewMemorySource()
	if err := source.LoadFile(fixturePath); err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	return source
}

func TestMemorySourceLoadFrozenFixture(t *testing.T) {
	source := loadFixtureSource(t)
	scopes, err := source.Scopes(context.Background())
	if err != nil {
		t.Fatalf("scopes: %v", err)
	}
	wantIDs := []string{
		"human:h1", "human:h2", "team:alpha", "team:beta",
		"agent:w1", "agent:w2", "project:p1", "project:p2",
	}
	if len(scopes) != len(wantIDs) {
		t.Fatalf("scopes = %d, want %d", len(scopes), len(wantIDs))
	}
	for i, want := range wantIDs {
		if scopes[i].ID != want {
			t.Fatalf("scopes[%d] = %q, want %q", i, scopes[i].ID, want)
		}
	}
	team, ok, err := source.Scope(context.Background(), "team:alpha")
	if err != nil || !ok {
		t.Fatalf("team scope: ok=%v err=%v", ok, err)
	}
	if team.Kind != ScopeTeam || team.Owner != "alpha" || team.Label != "Alpha" {
		t.Fatalf("team scope info = %+v", team)
	}
	agent, _, _ := source.Scope(context.Background(), "agent:w1")
	if agent.Team != "alpha" {
		t.Fatalf("agent team = %q, want alpha", agent.Team)
	}
	if _, ok, err := source.Scope(context.Background(), "team:missing"); err != nil || ok {
		t.Fatalf("unknown scope must be (false,nil), got ok=%v err=%v", ok, err)
	}
}

func TestMemorySourceAddValidation(t *testing.T) {
	valid := func() ScopeData {
		return ScopeData{
			Info: ScopeInfo{Kind: ScopeTeam, Owner: "alpha", Label: "Alpha"},
			Nodes: []Node{
				{ID: "n1", Kind: KindMemory, Path: "teams/alpha/a.md"},
				{ID: "n2", Kind: KindMemory, Path: "teams/alpha/b.md"},
			},
			Edges: []Edge{{Source: "n1", Target: "n2", Kind: EdgeWikilink}},
		}
	}
	cases := []struct {
		name    string
		mutate  func(*ScopeData)
		addSame bool
	}{
		{name: "invalid scope id", mutate: func(d *ScopeData) { d.Info = ScopeInfo{ID: "bogus"} }},
		{name: "kind mismatch", mutate: func(d *ScopeData) { d.Info.ID = "team:alpha"; d.Info.Kind = ScopeHuman }},
		{name: "owner mismatch", mutate: func(d *ScopeData) { d.Info.ID = "team:alpha"; d.Info.Owner = "beta" }},
		{name: "node without id or path", mutate: func(d *ScopeData) { d.Nodes[0].ID = ""; d.Nodes[0].Path = "" }},
		{name: "node with bad scope", mutate: func(d *ScopeData) { d.Nodes[0].Scope = "bogus" }},
		{name: "duplicate node id", mutate: func(d *ScopeData) { d.Nodes[1].ID = d.Nodes[0].ID; d.Nodes[1].Path = "teams/alpha/c.md" }},
		{name: "duplicate node path", mutate: func(d *ScopeData) { d.Nodes[1].Path = d.Nodes[0].Path }},
		{name: "edge to missing node", mutate: func(d *ScopeData) { d.Edges[0].Target = "n-missing" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := valid()
			tc.mutate(&data)
			err := NewMemorySource().Add(data)
			if err == nil {
				t.Fatalf("Add() = nil, want validation error")
			}
		})
	}

	t.Run("duplicate scope", func(t *testing.T) {
		source := NewMemorySource()
		if err := source.Add(valid()); err != nil {
			t.Fatalf("first add: %v", err)
		}
		if err := source.Add(valid()); err == nil {
			t.Fatalf("second add = nil, want duplicate error")
		}
	})
}

func TestMemorySourceLoadErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "invalid json", body: `{`},
		{name: "unknown field", body: `{"scopes":[],"bogus":1}`},
		{name: "bad indexed_at", body: `{"scopes":[{"id":"team:a","indexed_at":"not-a-time"}]}`},
		{name: "bad updated_at", body: `{"scopes":[{"id":"team:a","nodes":[{"kind":"memory","path":"p","updated_at":"nope"}]}]}`},
		{name: "edge missing node", body: `{"scopes":[{"id":"team:a","nodes":[{"kind":"memory","path":"p"}],"edges":[{"source":"p","target":"q","kind":"wikilink"}]}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := NewMemorySource().Load(io.NopCloser(strings.NewReader(tc.body))); err == nil {
				t.Fatalf("Load(%s) = nil, want error", tc.body)
			}
		})
	}
}

func TestMemorySourceTeamProjectionExcludesHuman(t *testing.T) {
	source := loadFixtureSource(t)
	ctx := context.Background()

	tree, err := source.Tree(ctx, "team:alpha", "", "")
	if err != nil {
		t.Fatalf("tree: %v", err)
	}
	if len(tree.Nodes) != 3 {
		t.Fatalf("team tree nodes = %d, want 3 (leaked human node filtered)", len(tree.Nodes))
	}
	for _, node := range tree.Nodes {
		if strings.HasPrefix(node.Scope, "human:") {
			t.Fatalf("team tree leaked human node %q scope %q", node.ID, node.Scope)
		}
	}

	graph, err := source.Graph(ctx, "team:alpha", DefaultGraphDepth, nil)
	if err != nil {
		t.Fatalf("graph: %v", err)
	}
	if len(graph.Nodes) != 3 || len(graph.Edges) != 2 {
		t.Fatalf("team graph = %d nodes/%d edges, want 3/2 (human node+edge filtered)", len(graph.Nodes), len(graph.Edges))
	}
	for _, node := range graph.Nodes {
		if node.ID == "n-a-leak" || strings.HasPrefix(node.Scope, "human:") {
			t.Fatalf("team graph leaked human node %q", node.ID)
		}
	}
	for _, edge := range graph.Edges {
		if edge.Target == "n-a-leak" || edge.Source == "n-a-leak" {
			t.Fatalf("team graph leaked edge touching human node: %+v", edge)
		}
	}

	if _, err := source.Content(ctx, "team:alpha", "teams/alpha/memory-digest/h1/private.md"); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("team content for human node = %v, want ErrNodeNotFound", err)
	}
	hits, err := source.Search(ctx, "team:alpha", "private", "keyword")
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits.Hits) != 0 {
		t.Fatalf("team search leaked human content: %+v", hits.Hits)
	}
}

func TestMemorySourceTreePagination(t *testing.T) {
	source := NewMemorySource()
	data := ScopeData{Info: ScopeInfo{Kind: ScopeTeam, Owner: "big"}}
	const total = 450
	for i := 0; i < total; i++ {
		data.Nodes = append(data.Nodes, Node{
			ID: fmt.Sprintf("n%03d", i), Kind: KindMemory,
			Path:  fmt.Sprintf("teams/big/memory/%03d.md", i),
			Group: []string{"memory", "digest"}[i%2],
		})
	}
	if err := source.Add(data); err != nil {
		t.Fatalf("add: %v", err)
	}
	ctx := context.Background()

	seen := 0
	cursor := ""
	pages := 0
	for {
		page, err := source.Tree(ctx, "team:big", "", cursor)
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		if len(page.Nodes) > TreePageSize {
			t.Fatalf("page %d = %d nodes, cap is %d", pages, len(page.Nodes), TreePageSize)
		}
		seen += len(page.Nodes)
		pages++
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if seen != total || pages != 3 {
		t.Fatalf("pagination saw %d nodes in %d pages, want %d in 3", seen, pages, total)
	}

	page, err := source.Tree(ctx, "team:big", "digest", "")
	if err != nil {
		t.Fatalf("group page: %v", err)
	}
	if len(page.Nodes) == 0 || page.NextCursor == "" {
		t.Fatalf("group page must be filtered and paginated: %d nodes, cursor %q", len(page.Nodes), page.NextCursor)
	}
	for _, node := range page.Nodes {
		if node.Group != "digest" {
			t.Fatalf("group filter leaked %q", node.Group)
		}
	}

	for _, bad := range []string{"not-base64!", "b2Zmc2V0", "bzo5OTk5"} {
		if _, err := source.Tree(ctx, "team:big", "", bad); !errors.Is(err, ErrInvalidCursor) {
			t.Fatalf("cursor %q error = %v, want ErrInvalidCursor", bad, err)
		}
	}
	if _, err := source.Tree(ctx, "team:missing", "", ""); !errors.Is(err, ErrScopeNotFound) {
		t.Fatalf("missing scope tree = %v, want ErrScopeNotFound", err)
	}
}

func TestMemorySourceGraphDepthAndKinds(t *testing.T) {
	source := loadFixtureSource(t)
	ctx := context.Background()
	cases := []struct {
		name      string
		depth     int
		kinds     []string
		wantNodes int
		wantEdges int
	}{
		{name: "depth 1", depth: 1, wantNodes: 2, wantEdges: 1},
		{name: "depth 2", depth: 2, wantNodes: 3, wantEdges: 2},
		{name: "depth 3 saturates", depth: 3, wantNodes: 3, wantEdges: 2},
		{name: "kinds topic", depth: 2, kinds: []string{KindTopic}, wantNodes: 1, wantEdges: 0},
		{name: "kinds topic+memory", depth: 1, kinds: []string{KindTopic, KindMemory}, wantNodes: 2, wantEdges: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			graph, err := source.Graph(ctx, "team:alpha", tc.depth, tc.kinds)
			if err != nil {
				t.Fatalf("graph: %v", err)
			}
			if len(graph.Nodes) != tc.wantNodes || len(graph.Edges) != tc.wantEdges {
				t.Fatalf("graph = %d nodes/%d edges, want %d/%d", len(graph.Nodes), len(graph.Edges), tc.wantNodes, tc.wantEdges)
			}
		})
	}

	cycle := NewMemorySource()
	if err := cycle.Add(ScopeData{
		Info: ScopeInfo{Kind: ScopeTeam, Owner: "loop"},
		Nodes: []Node{
			{ID: "a", Kind: KindMemory, Path: "a"},
			{ID: "b", Kind: KindMemory, Path: "b"},
		},
		Edges: []Edge{
			{Source: "a", Target: "b", Kind: EdgeWikilink},
			{Source: "b", Target: "a", Kind: EdgeWikilink},
		},
	}); err != nil {
		t.Fatalf("cycle add: %v", err)
	}
	graph, err := cycle.Graph(ctx, "team:loop", DefaultGraphDepth, nil)
	if err != nil {
		t.Fatalf("cycle graph: %v", err)
	}
	if len(graph.Nodes) != 2 || len(graph.Edges) != 2 {
		t.Fatalf("cycle graph = %d/%d, want 2/2 (rootless component kept)", len(graph.Nodes), len(graph.Edges))
	}
}

func TestMemorySourceSearch(t *testing.T) {
	source := loadFixtureSource(t)
	ctx := context.Background()

	hits, err := source.Search(ctx, "human:h1", "private", "keyword")
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits.Hits) != 1 || hits.Hits[0].Node.ID != "n-h1-memory" {
		t.Fatalf("human search = %+v, want n-h1-memory", hits.Hits)
	}
	if hits.Hits[0].Score <= 0 || hits.Hits[0].Snippet == "" {
		t.Fatalf("hit must carry score/snippet: %+v", hits.Hits[0])
	}
	if hits.Degraded {
		t.Fatalf("keyword mode must not be degraded")
	}

	hybrid, err := source.Search(ctx, "human:h1", "note", "hybrid")
	if err != nil {
		t.Fatalf("hybrid search: %v", err)
	}
	if !hybrid.Degraded {
		t.Fatalf("hybrid mode must report degraded=true without vectors")
	}
	if len(hybrid.Hits) == 0 {
		t.Fatalf("hybrid fallback must still return keyword hits")
	}
	if _, err := source.Search(ctx, "team:missing", "note", "keyword"); !errors.Is(err, ErrScopeNotFound) {
		t.Fatalf("missing scope search = %v, want ErrScopeNotFound", err)
	}
}

func TestMemorySourceSearchCap(t *testing.T) {
	source := NewMemorySource()
	data := ScopeData{Info: ScopeInfo{Kind: ScopeTeam, Owner: "cap"}}
	for i := 0; i < SearchLimit+20; i++ {
		data.Nodes = append(data.Nodes, Node{
			ID: fmt.Sprintf("n%03d", i), Kind: KindMemory,
			Path: fmt.Sprintf("teams/cap/%03d.md", i), Label: "shared note",
		})
	}
	if err := source.Add(data); err != nil {
		t.Fatalf("add: %v", err)
	}
	hits, err := source.Search(context.Background(), "team:cap", "note", "keyword")
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits.Hits) != SearchLimit {
		t.Fatalf("hits = %d, want cap %d", len(hits.Hits), SearchLimit)
	}
}

func TestMemorySourceReindexIdempotent(t *testing.T) {
	source := loadFixtureSource(t)
	ctx := context.Background()
	first, err := source.Reindex(ctx, "team:alpha")
	if err != nil {
		t.Fatalf("reindex: %v", err)
	}
	if first.Nodes != 3 || first.Edges != 2 || first.Version == "" {
		t.Fatalf("reindex result = %+v, want 3 nodes/2 edges/version", first)
	}
	second, err := source.Reindex(ctx, "team:alpha")
	if err != nil {
		t.Fatalf("second reindex: %v", err)
	}
	if second.Changed || second.Version != first.Version {
		t.Fatalf("second reindex = %+v, want idempotent version %q", second, first.Version)
	}
	if _, err := source.Reindex(ctx, "team:missing"); !errors.Is(err, ErrScopeNotFound) {
		t.Fatalf("missing scope reindex = %v, want ErrScopeNotFound", err)
	}
}
