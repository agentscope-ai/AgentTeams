package knowledge

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Source is the seam between the Knowledge API and the projection backend.
// It returns only the scope's raw projection; the handler applies caller ACL
// and the frozen response shapes. The team-scope invariant (no human:*
// nodes, no edges touching them) is enforced here, inside the projection, so
// every caller and every route sees the same filtered graph (1412-02 §5.5:
// "team 图构造时排除 human:*", acceptance "team 图无 human:*").
type Source interface {
	// Name identifies the backend for logs and tests ("memory", "unwired").
	Name() string
	Scopes(ctx context.Context) ([]ScopeInfo, error)
	Scope(ctx context.Context, id string) (ScopeInfo, bool, error)
	Tree(ctx context.Context, scopeID, group, cursor string) (TreePage, error)
	Graph(ctx context.Context, scopeID string, depth int, kinds []string) (GraphData, error)
	Content(ctx context.Context, scopeID, path string) (*Node, error)
	Search(ctx context.Context, scopeID, query, mode string) (SearchResult, error)
	Reindex(ctx context.Context, scopeID string) (ReindexResult, error)
}

// TreePage is one tree page plus the opaque cursor of the next page ("" when
// the page is the last one).
type TreePage struct {
	Nodes      []Node
	NextCursor string
}

// GraphData is the scope graph after depth/kinds projection.
type GraphData struct {
	Nodes []Node
	Edges []Edge
}

// Hit is one source-level search hit (converted to the public SearchHit by
// the handler).
type Hit struct {
	Node    Node
	Score   float64
	Snippet string
}

// SearchResult is a keyword (or keyword-fallback hybrid) result page.
type SearchResult struct {
	Hits     []Hit
	Degraded bool
}

// ReindexResult reports one idempotent projection rebuild.
type ReindexResult struct {
	Nodes     int
	Edges     int
	Version   string
	IndexedAt time.Time
	Changed   bool
}

// MemorySource is the deterministic contract-reference source: an in-memory
// projection loaded from a JSON fixture (see internal/modules/knowledge/
// testdata/fixture.json). It is what the contract tests and the e2e run
// against until the PC/ReMe indexer fills knowledge_nodes/knowledge_edges.
// It performs no I/O per request and holds no authority: every mutation of
// the real index must come from the indexer, never from this type.
type MemorySource struct {
	mu     sync.RWMutex
	scopes map[string]*memoryScope
	order  []string
}

type memoryScope struct {
	info      ScopeInfo
	nodes     []Node
	edges     []Edge
	version   string
	indexedAt time.Time
}

// NewMemorySource returns an empty reference source.
func NewMemorySource() *MemorySource {
	return &MemorySource{scopes: map[string]*memoryScope{}}
}

// Name implements Source.
func (s *MemorySource) Name() string { return "memory" }

// LoadFile loads a JSON fixture document from path.
func (s *MemorySource) LoadFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("knowledge: open fixture: %w", err)
	}
	defer f.Close()
	return s.Load(f)
}

// fixtureDoc is the JSON fixture schema used by tests and local runs:
//
//	{"scopes":[{"id":"team:alpha","label":"Alpha","nodes":[...],"edges":[...]}]}
//
// A node's scope defaults to the enclosing scope id; an explicit scope is how
// a fixture models a cross-scope node (e.g. a human: node that leaked into a
// team projection, which the team filter must drop).
type fixtureDoc struct {
	Scopes []fixtureScope `json:"scopes"`
}

type fixtureScope struct {
	ID        string        `json:"id"`
	Kind      string        `json:"kind,omitempty"`
	Owner     string        `json:"owner,omitempty"`
	Label     string        `json:"label,omitempty"`
	Parent    string        `json:"parent,omitempty"`
	Team      string        `json:"team,omitempty"`
	Teams     []string      `json:"teams,omitempty"`
	Members   []string      `json:"members,omitempty"`
	Stale     bool          `json:"stale,omitempty"`
	IndexedAt string        `json:"indexed_at,omitempty"`
	Nodes     []fixtureNode `json:"nodes,omitempty"`
	Edges     []fixtureEdge `json:"edges,omitempty"`
}

type fixtureNode struct {
	ID          string      `json:"id,omitempty"`
	Kind        string      `json:"kind"`
	Path        string      `json:"path"`
	Label       string      `json:"label,omitempty"`
	Scope       string      `json:"scope,omitempty"`
	Group       string      `json:"group,omitempty"`
	Virtual     bool        `json:"virtual,omitempty"`
	Resolved    bool        `json:"resolved,omitempty"`
	Indexed     bool        `json:"indexed,omitempty"`
	OriginAgent string      `json:"origin_agent,omitempty"`
	Content     string      `json:"content,omitempty"`
	ContentType string      `json:"content_type,omitempty"`
	ContentRef  *ContentRef `json:"content_ref,omitempty"`
	UpdatedAt   string      `json:"updated_at,omitempty"`
}

type fixtureEdge struct {
	Source string `json:"source"`
	Target string `json:"target"`
	Kind   string `json:"kind"`
}

// Load decodes a fixture document into the source. The whole document is
// validated before anything is installed: a malformed fixture must fail
// loudly, never serve a half-built projection.
func (s *MemorySource) Load(r io.Reader) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var doc fixtureDoc
	if err := dec.Decode(&doc); err != nil {
		return fmt.Errorf("knowledge: decode fixture: %w", err)
	}
	parsed := make([]ScopeData, 0, len(doc.Scopes))
	for i, fs := range doc.Scopes {
		data, err := fs.data()
		if err != nil {
			return fmt.Errorf("knowledge: fixture scope %d: %w", i, err)
		}
		parsed = append(parsed, data)
	}
	for _, data := range parsed {
		if err := s.Add(data); err != nil {
			return err
		}
	}
	return nil
}

// ScopeData is one scope's full projection, used by Add (tests) and by the
// fixture loader.
type ScopeData struct {
	Info  ScopeInfo
	Nodes []Node
	Edges []Edge
}

// Add installs one scope projection after validation. It is the programmatic
// equivalent of the fixture loader and exists for tests; production code
// wires a real Source instead.
func (s *MemorySource) Add(data ScopeData) error {
	if data.Info.ID == "" {
		data.Info.ID = MakeScope(data.Info.Kind, data.Info.Owner)
	}
	kind, owner, ok := ParseScope(data.Info.ID)
	if !ok {
		return fmt.Errorf("knowledge: invalid scope id %q", data.Info.ID)
	}
	if data.Info.Kind != "" && data.Info.Kind != kind {
		return fmt.Errorf("knowledge: scope %q kind %q does not match %q", data.Info.ID, data.Info.Kind, kind)
	}
	if data.Info.Owner != "" && data.Info.Owner != owner {
		return fmt.Errorf("knowledge: scope %q owner %q does not match %q", data.Info.ID, data.Info.Owner, owner)
	}
	data.Info.Kind, data.Info.Owner = kind, owner
	if data.Info.Label == "" {
		data.Info.Label = owner
	}
	now := time.Now().UTC()
	for i := range data.Nodes {
		node := &data.Nodes[i]
		if node.ID == "" {
			node.ID = node.Path
		}
		if node.ID == "" {
			return fmt.Errorf("knowledge: scope %q has a node without id/path", data.Info.ID)
		}
		if node.Scope == "" {
			node.Scope = data.Info.ID
		}
		if _, _, ok := ParseScope(node.Scope); !ok {
			return fmt.Errorf("knowledge: node %q has invalid scope %q", node.ID, node.Scope)
		}
		if node.Label == "" {
			node.Label = node.ID
		}
		if node.ContentType == "" && node.Content != "" {
			node.ContentType = "text/markdown"
		}
	}
	seenID := map[string]bool{}
	seenPath := map[string]bool{}
	for _, node := range data.Nodes {
		if seenID[node.ID] {
			return fmt.Errorf("knowledge: scope %q has duplicate node id %q", data.Info.ID, node.ID)
		}
		seenID[node.ID] = true
		if node.Path != "" {
			if seenPath[node.Path] {
				return fmt.Errorf("knowledge: scope %q has duplicate node path %q", data.Info.ID, node.Path)
			}
			seenPath[node.Path] = true
		}
	}
	for _, edge := range data.Edges {
		if !seenID[edge.Source] || !seenID[edge.Target] {
			return fmt.Errorf("knowledge: scope %q edge %q->%q references a missing node", data.Info.ID, edge.Source, edge.Target)
		}
	}
	if data.Info.IndexedAt.IsZero() {
		data.Info.IndexedAt = now
	}
	projection := &memoryScope{info: data.Info, nodes: data.Nodes, edges: data.Edges, indexedAt: data.Info.IndexedAt}
	// Version the projection exactly as the read path sees it (the team
	// human filter is part of the projection), so a reindex right after load
	// is idempotent.
	visibleNodes, visibleEdges := visibleProjection(projection)
	projection.version = versionOf(data.Info.ID, visibleNodes, visibleEdges)

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.scopes[data.Info.ID]; exists {
		return fmt.Errorf("knowledge: duplicate scope id %q", data.Info.ID)
	}
	s.scopes[data.Info.ID] = projection
	s.order = append(s.order, data.Info.ID)
	return nil
}

// Scopes implements Source.
func (s *MemorySource) Scopes(context.Context) ([]ScopeInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ScopeInfo, 0, len(s.order))
	for _, id := range s.order {
		out = append(out, cloneScopeInfo(s.scopes[id].info))
	}
	return out, nil
}

// Scope implements Source.
func (s *MemorySource) Scope(_ context.Context, id string) (ScopeInfo, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ms, ok := s.scopes[id]
	if !ok {
		return ScopeInfo{}, false, nil
	}
	return cloneScopeInfo(ms.info), true, nil
}

// Tree implements Source: path-ordered page of the scope projection with an
// optional group filter and a base64 opaque cursor.
func (s *MemorySource) Tree(_ context.Context, scopeID, group, cursor string) (TreePage, error) {
	offset, err := decodeCursor(cursor)
	if err != nil {
		return TreePage{}, err
	}
	s.mu.RLock()
	ms, ok := s.scopes[scopeID]
	if !ok {
		s.mu.RUnlock()
		return TreePage{}, ErrScopeNotFound
	}
	nodes, _ := visibleProjection(ms)
	s.mu.RUnlock()

	filtered := nodes[:0]
	for _, node := range nodes {
		if group != "" && node.Group != group {
			continue
		}
		filtered = append(filtered, node)
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].Path < filtered[j].Path })
	if offset > len(filtered) {
		return TreePage{}, ErrInvalidCursor
	}
	end := offset + TreePageSize
	if end > len(filtered) {
		end = len(filtered)
	}
	page := make([]Node, end-offset)
	copy(page, filtered[offset:end])
	next := ""
	if end < len(filtered) {
		next = encodeCursor(end)
	}
	return TreePage{Nodes: page, NextCursor: next}, nil
}

// Graph implements Source. Projection order: team-scope human/node filter,
// then ?kinds= node-kind filter, then depth as a BFS radius from the graph
// roots (nodes without incoming edges) over the remaining subgraph. Edges are
// kept only when both endpoints survive.
func (s *MemorySource) Graph(_ context.Context, scopeID string, depth int, kinds []string) (GraphData, error) {
	if depth <= 0 {
		depth = DefaultGraphDepth
	}
	s.mu.RLock()
	ms, ok := s.scopes[scopeID]
	if !ok {
		s.mu.RUnlock()
		return GraphData{}, ErrScopeNotFound
	}
	nodes, edges := visibleProjection(ms)
	s.mu.RUnlock()

	if len(kinds) > 0 {
		allowed := make(map[string]bool, len(kinds))
		for _, kind := range kinds {
			allowed[kind] = true
		}
		kept := nodes[:0]
		for _, node := range nodes {
			if allowed[node.Kind] {
				kept = append(kept, node)
			}
		}
		nodes = kept
		remaining := map[string]bool{}
		for _, node := range nodes {
			remaining[node.ID] = true
		}
		filtered := edges[:0]
		for _, edge := range edges {
			if remaining[edge.Source] && remaining[edge.Target] {
				filtered = append(filtered, edge)
			}
		}
		edges = filtered
	}

	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].Source != edges[j].Source {
			return edges[i].Source < edges[j].Source
		}
		if edges[i].Target != edges[j].Target {
			return edges[i].Target < edges[j].Target
		}
		return edges[i].Kind < edges[j].Kind
	})
	if len(nodes) == 0 {
		return GraphData{}, nil
	}

	inDegree := map[string]int{}
	for _, node := range nodes {
		inDegree[node.ID] = 0
	}
	for _, edge := range edges {
		inDegree[edge.Target]++
	}
	dist := make(map[string]int, len(nodes))
	queue := make([]string, 0, len(nodes))
	for _, node := range nodes {
		if inDegree[node.ID] == 0 {
			dist[node.ID] = 0
			queue = append(queue, node.ID)
		}
	}
	if len(queue) == 0 {
		// Pure cycle (no root): the whole component is the depth-0 set.
		for _, node := range nodes {
			dist[node.ID] = 0
		}
	}
	adjacency := map[string][]string{}
	for _, edge := range edges {
		adjacency[edge.Source] = append(adjacency[edge.Source], edge.Target)
	}
	for head := 0; head < len(queue); head++ {
		current := queue[head]
		if dist[current] >= depth {
			continue
		}
		for _, target := range adjacency[current] {
			if _, seen := dist[target]; seen {
				continue
			}
			dist[target] = dist[current] + 1
			queue = append(queue, target)
		}
	}
	keptNodes := make([]Node, 0, len(nodes))
	keptIDs := map[string]bool{}
	for _, node := range nodes {
		if d, ok := dist[node.ID]; ok && d <= depth {
			keptNodes = append(keptNodes, node)
			keptIDs[node.ID] = true
		}
	}
	keptEdges := make([]Edge, 0, len(edges))
	for _, edge := range edges {
		if keptIDs[edge.Source] && keptIDs[edge.Target] {
			keptEdges = append(keptEdges, edge)
		}
	}
	return GraphData{Nodes: keptNodes, Edges: keptEdges}, nil
}

// Content implements Source: exact path lookup inside the scope projection.
func (s *MemorySource) Content(_ context.Context, scopeID, path string) (*Node, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ms, ok := s.scopes[scopeID]
	if !ok {
		return nil, ErrScopeNotFound
	}
	nodes, _ := visibleProjection(ms)
	for i := range nodes {
		if nodes[i].Path == path {
			node := nodes[i]
			return &node, nil
		}
	}
	return nil, ErrNodeNotFound
}

// Search implements Source. The reference source has no vectors, so
// mode=hybrid is served as a keyword fallback with degraded=true (the
// dashboard's degraded signal, 1412-01 L157). Ranking is deterministic:
// label hit 2, path hit 1, content hit 0.5; ties break on path.
func (s *MemorySource) Search(_ context.Context, scopeID, query, mode string) (SearchResult, error) {
	s.mu.RLock()
	ms, ok := s.scopes[scopeID]
	if !ok {
		s.mu.RUnlock()
		return SearchResult{}, ErrScopeNotFound
	}
	nodes, _ := visibleProjection(ms)
	s.mu.RUnlock()

	needle := strings.ToLower(query)
	hits := make([]Hit, 0, 8)
	for _, node := range nodes {
		score := 0.0
		if strings.Contains(strings.ToLower(node.Label), needle) {
			score += 2
		}
		if strings.Contains(strings.ToLower(node.Path), needle) {
			score++
		}
		if strings.Contains(strings.ToLower(node.Content), needle) {
			score += 0.5
		}
		if score == 0 {
			continue
		}
		hits = append(hits, Hit{Node: node, Score: score, Snippet: snippetOf(node)})
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Node.Path < hits[j].Node.Path
	})
	if len(hits) > SearchLimit {
		hits = hits[:SearchLimit]
	}
	return SearchResult{Hits: hits, Degraded: mode == "hybrid"}, nil
}

// Reindex implements Source: recompute the projection version; the reference
// source is static, so a repeated call reports changed=false with the same
// version (idempotency, acceptance "reindex 幂等").
func (s *MemorySource) Reindex(_ context.Context, scopeID string) (ReindexResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ms, ok := s.scopes[scopeID]
	if !ok {
		return ReindexResult{}, ErrScopeNotFound
	}
	nodes, edges := visibleProjection(ms)
	version := versionOf(ms.info.ID, nodes, edges)
	changed := version != ms.version
	if changed {
		ms.version = version
		ms.indexedAt = time.Now().UTC()
	}
	return ReindexResult{
		Nodes: len(nodes), Edges: len(edges), Version: ms.version,
		IndexedAt: ms.indexedAt, Changed: changed,
	}, nil
}

// visibleProjection returns the scope's nodes/edges after the hard scope
// invariant: a team scope never exposes human:* nodes or edges touching them
// (1412-02 §5.5, SCOPE-MODEL §6.5 "team 图不含 human:*"). Agent/team/...
// publication gating for agent content is the indexer's duty (not this
// slice); a team projection can only ever contain what the indexer wrote.
func visibleProjection(ms *memoryScope) ([]Node, []Edge) {
	nodes := make([]Node, 0, len(ms.nodes))
	if ms.info.Kind != ScopeTeam {
		nodes = append(nodes, ms.nodes...)
		return nodes, append([]Edge(nil), ms.edges...)
	}
	hidden := map[string]bool{}
	for _, node := range ms.nodes {
		if kind, _, ok := ParseScope(node.Scope); ok && kind == ScopeHuman {
			hidden[node.ID] = true
			continue
		}
		nodes = append(nodes, node)
	}
	edges := make([]Edge, 0, len(ms.edges))
	for _, edge := range ms.edges {
		if hidden[edge.Source] || hidden[edge.Target] {
			continue
		}
		edges = append(edges, edge)
	}
	return nodes, edges
}

func cloneScopeInfo(in ScopeInfo) ScopeInfo {
	out := in
	out.Teams = append([]string(nil), in.Teams...)
	out.Members = append([]string(nil), in.Members...)
	return out
}

// versionOf is the projection content hash: rebuild-stable across processes
// (sorted nodes by id, sorted edges) so reindex idempotency is observable.
// Node.UpdatedAt is the rebuild/index stamp, not projection content: it is
// normalized before hashing so a rebuild over unchanged data reproduces the
// same version (PC nodes carry the probe-time stamp, which would otherwise
// make every reindex report changed=true).
func versionOf(scopeID string, nodes []Node, edges []Edge) string {
	sortedNodes := append([]Node(nil), nodes...)
	for i := range sortedNodes {
		sortedNodes[i].UpdatedAt = time.Time{}
	}
	sort.Slice(sortedNodes, func(i, j int) bool { return sortedNodes[i].ID < sortedNodes[j].ID })
	sortedEdges := append([]Edge(nil), edges...)
	sort.Slice(sortedEdges, func(i, j int) bool {
		if sortedEdges[i].Source != sortedEdges[j].Source {
			return sortedEdges[i].Source < sortedEdges[j].Source
		}
		if sortedEdges[i].Target != sortedEdges[j].Target {
			return sortedEdges[i].Target < sortedEdges[j].Target
		}
		return sortedEdges[i].Kind < sortedEdges[j].Kind
	})
	payload := struct {
		Scope string `json:"scope"`
		Nodes []Node `json:"nodes"`
		Edges []Edge `json:"edges"`
	}{scopeID, sortedNodes, sortedEdges}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func snippetOf(node Node) string {
	if node.Content == "" {
		return node.Label
	}
	const max = 160
	runes := []rune(strings.TrimSpace(node.Content))
	if len(runes) <= max {
		return string(runes)
	}
	return string(runes[:max]) + "…"
}

// encodeCursor / decodeCursor implement the opaque tree cursor. The
// projection is a static, path-sorted list, so an offset is sufficient and
// stateless; the base64 wrapping keeps clients from depending on the number.
func encodeCursor(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte("o:" + strconv.Itoa(offset)))
}

func decodeCursor(raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || !strings.HasPrefix(string(decoded), "o:") {
		return 0, ErrInvalidCursor
	}
	offset, err := strconv.Atoi(strings.TrimPrefix(string(decoded), "o:"))
	if err != nil || offset < 0 {
		return 0, ErrInvalidCursor
	}
	return offset, nil
}

// fixtureScope converts one JSON fixture scope into a validated ScopeData.
func (fs fixtureScope) data() (ScopeData, error) {
	info := ScopeInfo{
		ID: fs.ID, Kind: ScopeKind(fs.Kind), Owner: fs.Owner, Label: fs.Label,
		Parent: fs.Parent, Team: fs.Team, Teams: fs.Teams, Members: fs.Members,
		Stale: fs.Stale,
	}
	if fs.IndexedAt != "" {
		parsed, err := time.Parse(time.RFC3339, fs.IndexedAt)
		if err != nil {
			return ScopeData{}, fmt.Errorf("indexed_at %q: %w", fs.IndexedAt, err)
		}
		info.IndexedAt = parsed.UTC()
	}
	data := ScopeData{Info: info}
	for _, fn := range fs.Nodes {
		node := Node{
			ID: fn.ID, Kind: fn.Kind, Path: fn.Path, Label: fn.Label,
			Scope: fn.Scope, Group: fn.Group, Virtual: fn.Virtual,
			Resolved: fn.Resolved, Indexed: fn.Indexed,
			OriginAgent: fn.OriginAgent, Content: fn.Content,
			ContentType: fn.ContentType, ContentRef: fn.ContentRef,
		}
		if fn.UpdatedAt != "" {
			parsed, err := time.Parse(time.RFC3339, fn.UpdatedAt)
			if err != nil {
				return ScopeData{}, fmt.Errorf("node %q updated_at %q: %w", fn.ID, fn.UpdatedAt, err)
			}
			node.UpdatedAt = parsed.UTC()
		}
		data.Nodes = append(data.Nodes, node)
	}
	for _, fe := range fs.Edges {
		data.Edges = append(data.Edges, Edge{Source: fe.Source, Target: fe.Target, Kind: fe.Kind})
	}
	return data, nil
}
