package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type fakeGraphSource struct {
	snapshot *GraphSnapshot
	err      error
	owners   []string
}

func (f *fakeGraphSource) GraphSnapshot(_ context.Context, owner string) (*GraphSnapshot, error) {
	f.owners = append(f.owners, owner)
	if f.err != nil {
		return nil, f.err
	}
	return f.snapshot, nil
}

func agentProjectionFixture(t *testing.T) (*fakeObjectStore, map[string]string) {
	t.Helper()
	t1 := time.Date(2026, 11, 17, 8, 0, 0, 0, time.UTC)
	keys := []string{
		"agents/w1/.qwenpaw/workspaces/default/memory/2026-12-14.md",
		"agents/w1/.qwenpaw/workspaces/default/memory/orphan.md",
		"agents/w1/.qwenpaw/workspaces/default/digest/wiki/a.md",
		"agents/w1/memory/top.md",
		"agents/w1/runtime/health.json",
	}
	bodies := map[string]string{
		keys[0]: "# Daily\nSee [[memory/orphan.md]]",
		keys[1]: "# Orphan\n[[memory/2026-12-14.md]]",
		keys[2]: "# A\nSee [[memory/orphan.md]]",
		keys[3]: "# Top\nSources: memory/orphan.md\n",
		keys[4]: "{}",
	}
	var objects []S3Object
	for _, key := range keys {
		objects = append(objects, S3Object{Key: key, Size: int64(len(bodies[key])), LastModified: t1})
	}
	return &fakeObjectStore{objects: objects, bodies: bodies}, bodies
}

func TestAgentProjectionUsesReMeGraphSnapshot(t *testing.T) {
	store, _ := agentProjectionFixture(t)
	graph := &fakeGraphSource{snapshot: &GraphSnapshot{
		Version: 1,
		Nodes: []GraphSnapshotNode{
			{ID: "virtual:wiki", Path: "digest/wiki", Name: "wiki", Indexed: false, Virtual: true},
			{ID: "virtual:personal", Path: "digest/personal", Name: "personal", Indexed: false, Virtual: true},
			{ID: "virtual:procedure", Path: "digest/procedure", Name: "procedure", Indexed: false, Virtual: true},
			{ID: "digest/wiki/a.md", Path: "digest/wiki/a.md", Name: "A", Indexed: true, Virtual: false, Section: "digest", RelativePath: "wiki/a.md"},
			{ID: "memory/2026-12-14.md", Path: "memory/2026-12-14.md", Name: "Daily", Indexed: true, Virtual: false, Section: "daily", RelativePath: "2026-12-14.md"},
			{ID: "memory/top.md", Path: "memory/top.md", Name: "Top", Indexed: true, Virtual: false},
			{ID: "digest/wiki/ghost.md", Path: "digest/wiki/ghost.md", Name: "Ghost", Indexed: true, Virtual: false},
		},
		Edges: []GraphSnapshotEdge{
			{Source: "virtual:wiki", Target: "digest/wiki/a.md", TargetAnchor: "intro"},
			{Source: "digest/wiki/a.md", Target: "memory/2026-12-14.md", TargetAnchor: "daily"},
			{Source: "digest/wiki/a.md", Target: "memory/2026-12-14.md", TargetAnchor: "daily-2"},
			{Source: "memory/top.md", Target: "digest/wiki/ghost.md"},
			{Source: "memory/top.md", Target: "digest/wiki/missing.md"},
		},
	}}
	x := &Indexer{
		Objects: store,
		Bucket:  "bkt",
		Log:     testLog(),
		Now:     func() time.Time { return testNow },
		Graph:   graph,
	}
	built, edges, err := x.agentProjection(context.Background(), "w1")
	if err != nil {
		t.Fatalf("agentProjection: %v", err)
	}
	if len(graph.owners) != 1 || graph.owners[0] != "w1" {
		t.Fatalf("GraphSnapshot owners = %v", graph.owners)
	}
	byID := map[string]*builtNode{}
	for i := range built {
		byID[built[i].node.ID] = &built[i]
	}
	// 4 S3 files + 3 virtual category roots + 1 unmatched snapshot file.
	if len(built) != 8 {
		t.Fatalf("nodes = %d, want 8: %v", len(built), idsOfBuilt(built))
	}

	nestedDaily := byID[".qwenpaw/workspaces/default/memory/2026-12-14.md"]
	if nestedDaily == nil || nestedDaily.node.GraphExclude {
		t.Fatalf("matched daily node missing or graph-excluded: %+v", nestedDaily)
	}
	orphan := byID[".qwenpaw/workspaces/default/memory/orphan.md"]
	if orphan == nil || !orphan.node.GraphExclude {
		t.Fatalf("unlinked S3 file must stay tree-only: %+v", orphan)
	}
	if byID["memory/top.md"] == nil || byID["memory/top.md"].node.GraphExclude {
		t.Fatal("exact canonical path did not match snapshot file")
	}
	var orphanMeta nodeMeta
	if err := json.Unmarshal([]byte(orphan.meta), &orphanMeta); err != nil {
		t.Fatalf("orphan meta: %v", err)
	}
	if !orphanMeta.GraphExclude || orphanMeta.GraphSource != graphSourceReMeSnapshot {
		t.Fatalf("orphan graph meta = %+v", orphanMeta)
	}
	var matchedMeta nodeMeta
	if err := json.Unmarshal([]byte(nestedDaily.meta), &matchedMeta); err != nil {
		t.Fatalf("daily meta: %v", err)
	}
	if matchedMeta.GraphExclude || matchedMeta.GraphSource != graphSourceReMeSnapshot {
		t.Fatalf("matched graph meta = %+v", matchedMeta)
	}

	virtual := byID["virtual:wiki"]
	if virtual == nil {
		t.Fatal("virtual:wiki node missing")
	}
	if !virtual.node.Virtual || virtual.node.Indexed || virtual.node.GraphExclude ||
		virtual.node.Kind != KindDigest || virtual.node.Group != KindDigest ||
		virtual.node.Path != "digest/wiki" || virtual.node.Label != "wiki" {
		t.Fatalf("virtual node wrong: %+v", virtual.node)
	}
	var virtualMeta nodeMeta
	if err := json.Unmarshal([]byte(virtual.meta), &virtualMeta); err != nil {
		t.Fatalf("virtual meta: %v", err)
	}
	if !virtualMeta.Virtual || !virtualMeta.NotIndexed || virtualMeta.GraphExclude ||
		virtualMeta.GraphSource != graphSourceReMeSnapshot {
		t.Fatalf("virtual meta = %+v", virtualMeta)
	}

	ghost := byID["digest/wiki/ghost.md"]
	if ghost == nil || ghost.node.Resolved || ghost.node.GraphExclude {
		t.Fatalf("unmatched snapshot node wrong: %+v", ghost)
	}

	wantEdges := map[Edge]bool{
		{Source: "virtual:wiki", Target: ".qwenpaw/workspaces/default/digest/wiki/a.md", Kind: EdgeContains}:                                     true,
		{Source: ".qwenpaw/workspaces/default/digest/wiki/a.md", Target: ".qwenpaw/workspaces/default/memory/2026-12-14.md", Kind: EdgeWikilink}: true,
		{Source: "memory/top.md", Target: "digest/wiki/ghost.md", Kind: EdgeWikilink}:                                                            true,
	}
	if len(edges) != len(wantEdges) {
		t.Fatalf("edges = %v, want %v", edges, wantEdges)
	}
	for _, edge := range edges {
		if !wantEdges[edge] {
			t.Errorf("unexpected edge %v", edge)
		}
	}
}

func TestAgentProjectionGraphSnapshotFallback(t *testing.T) {
	store, bodies := agentProjectionFixture(t)
	graph := &fakeGraphSource{err: errors.New("worker unreachable")}
	x := &Indexer{
		Objects: store,
		Bucket:  "bkt",
		Log:     testLog(),
		Now:     func() time.Time { return testNow },
		Graph:   graph,
	}
	built, edges, err := x.agentProjection(context.Background(), "w1")
	if err != nil {
		t.Fatalf("agentProjection: %v", err)
	}
	if len(graph.owners) != 1 {
		t.Fatalf("graph should be attempted once, got %v", graph.owners)
	}
	for _, bn := range built {
		if bn.node.Virtual || bn.node.GraphExclude {
			t.Fatalf("fallback must not create virtual/excluded nodes: %+v", bn.node)
		}
		var meta nodeMeta
		if err := json.Unmarshal([]byte(bn.meta), &meta); err != nil {
			t.Fatalf("meta: %v", err)
		}
		if meta.GraphSource != graphSourceS3Wikilink || meta.GraphExclude {
			t.Fatalf("fallback meta = %+v", meta)
		}
	}
	if !strings.Contains(strings.Join(edgeStrings(edges), ","), "memory/orphan.md") {
		t.Fatalf("fallback edges do not include S3 wikilinks: %v", edges)
	}
	if len(bodies) == 0 {
		t.Fatal("fixture bodies missing")
	}
}

func edgeStrings(edges []Edge) []string {
	out := make([]string, 0, len(edges))
	for _, e := range edges {
		out = append(out, e.Source+"->"+e.Target+":"+e.Kind)
	}
	return out
}

func TestAgentProjectionSkipsGraphSnapshotWithoutFiles(t *testing.T) {
	store := &fakeObjectStore{objects: []S3Object{{Key: "agents/w1/runtime/health.json"}}, bodies: map[string]string{"agents/w1/runtime/health.json": "{}"}}
	graph := &fakeGraphSource{snapshot: &GraphSnapshot{Version: 1, Nodes: []GraphSnapshotNode{{ID: "virtual:wiki", Path: "digest/wiki", Virtual: true}}}}
	x := &Indexer{Objects: store, Bucket: "bkt", Log: testLog(), Graph: graph}
	built, edges, err := x.agentProjection(context.Background(), "w1")
	if err != nil {
		t.Fatalf("agentProjection: %v", err)
	}
	if len(built) != 0 || len(edges) != 0 || len(graph.owners) != 0 {
		t.Fatalf("empty file projection must not create graph-only scope: nodes=%d edges=%d graphCalls=%v", len(built), len(edges), graph.owners)
	}
}

func TestNodeFromRowRestoresGraphFlags(t *testing.T) {
	scope := "agent:w1"
	updatedAt := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	excluded, _ := nodeFromRow(scope, "memory/tree.md", KindMemory, "memory/tree.md", "Tree", 0,
		`{"node_scope":"agent:w1","graph_source":"reme-graph-snapshot","graph_exclude":true}`, updatedAt)
	if !excluded.GraphExclude || excluded.Virtual || !excluded.Resolved || !excluded.Indexed {
		t.Fatalf("excluded node flags = %+v", excluded)
	}
	virtual, _ := nodeFromRow(scope, "virtual:wiki", KindDigest, "digest/wiki", "wiki", 0,
		`{"node_scope":"agent:w1","group":"digest","graph_source":"reme-graph-snapshot","virtual":true,"not_indexed":true}`, updatedAt)
	if !virtual.Virtual || virtual.Indexed || virtual.GraphExclude || !virtual.Resolved {
		t.Fatalf("virtual node flags = %+v", virtual)
	}
	unresolved, _ := nodeFromRow(scope, "digest/wiki/ghost.md", KindDigest, "digest/wiki/ghost.md", "Ghost", 0,
		`{"node_scope":"agent:w1","graph_source":"reme-graph-snapshot","unresolved":true}`, updatedAt)
	if unresolved.Resolved || unresolved.Virtual || unresolved.GraphExclude {
		t.Fatalf("unresolved node flags = %+v", unresolved)
	}
}
