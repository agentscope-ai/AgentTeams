package knowledge

import (
	"encoding/json"
	"testing"
)

func projectedNode(id, scope string, indexed bool) Node {
	return Node{
		ID: id, Kind: "memory", Path: "/mem/" + id + ".md", Label: id,
		Scope: scope, Resolved: true, Indexed: indexed,
	}
}

// TestProjectGraphScopeLocal pins the isolation rule: another anchor's nodes
// never appear, and an edge that touches a node outside the scope is dropped
// even when one endpoint belongs to the target scope.
func TestProjectGraphScopeLocal(t *testing.T) {
	nodes := []Node{
		projectedNode("t1", "team:t1", true),
		projectedNode("t2", "team:t1", false),
		projectedNode("h1", "human:h1", true),
	}
	edges := []Edge{
		{Source: "t1", Target: "t2", Kind: "wikilink"},
		{Source: "t1", Target: "h1", Kind: "reference"}, // crosses scopes
		{Source: "h1", Target: "h1", Kind: "reference"}, // other scope only
	}
	got := ProjectGraph("team:t1", DefaultGraphDepth, nodes, edges)
	if got.Scope != "team:t1" || got.Depth != DefaultGraphDepth {
		t.Fatalf("response scope/depth = %q/%d", got.Scope, got.Depth)
	}
	if len(got.Nodes) != 2 || got.Nodes[0].ID != "t1" || got.Nodes[1].ID != "t2" {
		t.Fatalf("nodes = %+v", got.Nodes)
	}
	for _, n := range got.Nodes {
		if n.Scope != "team:t1" {
			t.Fatalf("leaked node %+v", n)
		}
	}
	if len(got.Edges) != 1 || got.Edges[0].Source != "t1" || got.Edges[0].Target != "t2" {
		t.Fatalf("edges = %+v", got.Edges)
	}
}

// TestProjectGraphDeterministic pins the ordering rule: shuffled input renders
// the same bytes, which is what makes an ETagged graph response possible.
func TestProjectGraphDeterministic(t *testing.T) {
	a := []Node{
		projectedNode("n3", "human:h1", false),
		projectedNode("n1", "human:h1", true),
		projectedNode("n2", "human:h1", true),
	}
	b := []Node{a[2], a[0], a[1]}
	edgesA := []Edge{
		{Source: "n3", Target: "n1", Kind: "reference"},
		{Source: "n1", Target: "n2", Kind: "wikilink"},
	}
	edgesB := []Edge{edgesA[1], edgesA[0]}
	first, err := json.Marshal(ProjectGraph("human:h1", 2, a, edgesA))
	if err != nil {
		t.Fatal(err)
	}
	second, err := json.Marshal(ProjectGraph("human:h1", 2, b, edgesB))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatalf("non-deterministic:\n%s\n%s", first, second)
	}
	want := `{"scope":"human:h1","depth":2,"nodes":[{"id":"n1","kind":"memory","path":"/mem/n1.md","label":"n1","scope":"human:h1","virtual":false,"resolved":true,"indexed":true},{"id":"n2","kind":"memory","path":"/mem/n2.md","label":"n2","scope":"human:h1","virtual":false,"resolved":true,"indexed":true},{"id":"n3","kind":"memory","path":"/mem/n3.md","label":"n3","scope":"human:h1","virtual":false,"resolved":true,"indexed":false}],"edges":[{"source":"n1","target":"n2","kind":"wikilink"},{"source":"n3","target":"n1","kind":"reference"}],"stale":false,"degraded":false}`
	if string(first) != want {
		t.Fatalf("frozen JSON drift:\n got: %s\nwant: %s", first, want)
	}
}

func TestProjectGraphDepthAndEmpty(t *testing.T) {
	for _, tc := range []struct{ in, want int }{{0, DefaultGraphDepth}, {-3, DefaultGraphDepth}, {3, 3}, {99, MaxGraphDepth}} {
		got := ProjectGraph("agent:a1", tc.in, nil, nil)
		if got.Depth != tc.want {
			t.Fatalf("depth %d -> %d, want %d", tc.in, got.Depth, tc.want)
		}
	}
	raw, err := json.Marshal(ProjectGraph("agent:a1", 1, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"scope":"agent:a1","depth":1,"nodes":[],"edges":[],"stale":false,"degraded":false}`
	if string(raw) != want {
		t.Fatalf("empty graph = %s, want %s", raw, want)
	}
}
