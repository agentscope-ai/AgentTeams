package knowledge

import "sort"

// ProjectGraph renders one anchor's derived rows into the frozen public graph
// response (1412-02 §4.2). The schema itself stays owned by this module
// (GraphNode/GraphResponse); this pure builder is the W0b graph-shape
// skeleton the W4 indexer will use once it fills Node rows from
// knowledge_nodes/knowledge_edges, and it fixes the two response rules the
// contract pins down:
//
//   - scope-local: only nodes whose Scope equals the target scope are
//     projected, and an edge is projected only when both of its endpoints
//     are — a response never carries another anchor's nodes or edges;
//   - deterministic: nodes are sorted by id and edges by (source, target,
//     kind), so the same rows always render the same bytes and the response
//     can be ETagged in W4.
//
// depth is clamped to [1, MaxGraphDepth]; a non-positive value uses
// DefaultGraphDepth. Empty projections marshal nodes/edges as [] (never
// null), matching the frozen response shape.
func ProjectGraph(scope string, depth int, nodes []Node, edges []Edge) GraphResponse {
	if depth <= 0 {
		depth = DefaultGraphDepth
	}
	if depth > MaxGraphDepth {
		depth = MaxGraphDepth
	}
	kept := make(map[string]struct{}, len(nodes))
	out := make([]GraphNode, 0, len(nodes))
	for _, n := range nodes {
		if n.Scope != scope {
			continue
		}
		kept[n.ID] = struct{}{}
		out = append(out, graphNodeOf(n))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })

	keptEdges := make([]Edge, 0, len(edges))
	for _, e := range edges {
		if _, ok := kept[e.Source]; !ok {
			continue
		}
		if _, ok := kept[e.Target]; !ok {
			continue
		}
		keptEdges = append(keptEdges, e)
	}
	sort.Slice(keptEdges, func(i, j int) bool {
		a, b := keptEdges[i], keptEdges[j]
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		if a.Target != b.Target {
			return a.Target < b.Target
		}
		return a.Kind < b.Kind
	})
	return GraphResponse{Scope: scope, Depth: depth, Nodes: out, Edges: keptEdges}
}
