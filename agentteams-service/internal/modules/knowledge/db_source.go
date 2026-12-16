package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
)

// db_source.go is the production Source: it serves the six Knowledge
// routes from the ops-schema projection tables (knowledge_nodes/
// knowledge_edges) the Indexer fills from ReMe object storage (agent
// scopes) and the PowerContext proxy (human/team/project scopes).

// Node bodies are not stored in the DB (the schema has no content
// column): Content() fetches them live from the backing store at read
// time — agent nodes from object storage, PC nodes from the artifact
// detail route. The meta JSON column carries the origin facts needed for
// that fetch plus the search snippet and the tree group.

// DBSource reads the ops-schema projection tables.
type DBSource struct {
	DB      *sql.DB
	Indexer *Indexer // owns Reindex plus the backing-store access for Content
	Log     *slog.Logger
	Now     func() time.Time

	// freshness state (see freshness.go): per-scope TTL/single-flight/dirty
	// tracking for the projection reads.
	freshMu sync.Mutex
	fresh   map[string]*scopeFreshness
}

// NewDBSource builds the source over the ops pool.
func NewDBSource(db *sql.DB, ix *Indexer, lg *slog.Logger) *DBSource {
	if lg == nil {
		lg = slog.Default()
	}
	return &DBSource{DB: db, Indexer: ix, Log: lg, Now: time.Now}
}

// Name implements Source.
func (s *DBSource) Name() string { return "db" }

// indexedNode is one knowledge_nodes row plus its meta payload.
type indexedNode struct {
	Node
	meta nodeMeta
}

// Scopes lists every scope that is registered in pc_anchors (the honest
// "registered but not yet indexed" scopes, empty projection) or that has
// indexed rows in knowledge_nodes (agent scopes that exist only through
// indexed data).
func (s *DBSource) Scopes(ctx context.Context) ([]ScopeInfo, error) {
	type scopeKey struct{ typ, id string }
	known := map[scopeKey]*ScopeInfo{}
	rows, err := s.DB.QueryContext(ctx,
		`SELECT anchor_type, anchor_id FROM pc_anchors
	UNION
	SELECT anchor_type, anchor_id FROM knowledge_nodes`)
	if err != nil {
		return nil, fmt.Errorf("knowledge/db: list scopes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var typ, id string
		if err := rows.Scan(&typ, &id); err != nil {
			return nil, fmt.Errorf("knowledge/db: scan scope row: %w", err)
		}
		kind := ScopeKind(typ)
		switch kind {
		case ScopeHuman, ScopeTeam, ScopeAgent, ScopeProject:
		default:
			continue // unknown anchor_type row: skip, not a scope
		}
		k := scopeKey{typ: typ, id: id}
		if info, ok := known[k]; ok {
			_ = info
			continue
		}
		info := ScopeInfo{ID: MakeScope(kind, id), Kind: kind, Owner: id, Label: id}
		known[k] = &info
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/db: list scopes: %w", err)
	}

	for _, info := range known {
		var maxAt sql.NullTime
		if err := s.DB.QueryRowContext(ctx,
			`SELECT MAX(updated_at) FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=?`,
			string(info.Kind), info.Owner).Scan(&maxAt); err != nil {
			return nil, fmt.Errorf("knowledge/db: scope indexed_at %s: %w", info.ID, err)
		}
		if maxAt.Valid {
			info.IndexedAt = maxAt.Time.UTC()
		}
		info.Stale = s.ScopeStale(info.ID)
	}

	out := make([]ScopeInfo, 0, len(known))
	for _, info := range known {
		out = append(out, *info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Scope implements Source.
func (s *DBSource) Scope(ctx context.Context, id string) (ScopeInfo, bool, error) {
	kind, owner, ok := ParseScope(id)
	if !ok {
		return ScopeInfo{}, false, ErrScopeNotFound
	}
	return s.scopeInfo(ctx, kind, owner)
}

// scopeInfo loads one scope catalog entry from pc_anchors (registration)
// and knowledge_nodes (indexed rows). found=false means neither table
// knows the anchor.
func (s *DBSource) scopeInfo(ctx context.Context, kind ScopeKind, owner string) (ScopeInfo, bool, error) {
	info := ScopeInfo{ID: MakeScope(kind, owner), Kind: kind, Owner: owner, Label: owner}
	var registered, indexed int
	if err := s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pc_anchors WHERE anchor_type=? AND anchor_id=?`,
		string(kind), owner).Scan(&registered); err != nil {
		return ScopeInfo{}, false, fmt.Errorf("knowledge/db: lookup anchor %s:%s: %w", kind, owner, err)
	}
	if err := s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=?`,
		string(kind), owner).Scan(&indexed); err != nil {
		return ScopeInfo{}, false, fmt.Errorf("knowledge/db: lookup nodes %s:%s: %w", kind, owner, err)
	}
	if registered == 0 && indexed == 0 {
		return ScopeInfo{}, false, nil
	}
	var maxAt sql.NullTime
	if err := s.DB.QueryRowContext(ctx,
		`SELECT MAX(updated_at) FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=?`,
		string(kind), owner).Scan(&maxAt); err != nil {
		return ScopeInfo{}, false, fmt.Errorf("knowledge/db: indexed_at %s:%s: %w", kind, owner, err)
	}
	if maxAt.Valid {
		info.IndexedAt = maxAt.Time.UTC()
	}
	info.Stale = s.ScopeStale(info.ID)
	return info, true, nil
}

// Tree implements Source: path-ordered page of the scope projection with an
// optional group filter and the same base64 opaque cursor as the reference
// source.
func (s *DBSource) Tree(ctx context.Context, scopeID, group, cursor string) (TreePage, error) {
	offset, err := decodeCursor(cursor)
	if err != nil {
		return TreePage{}, err
	}
	info, ok, err := s.scopeForRead(ctx, scopeID)
	if err != nil || !ok {
		return TreePage{}, ErrScopeNotFound
	}
	nodes, err := s.loadNodes(ctx, info.Kind, info.Owner)
	if err != nil {
		return TreePage{}, err
	}
	projected := make([]Node, 0, len(nodes))
	for _, in := range nodes {
		if in.Node.Virtual {
			continue // ReMe graph category roots are graph-only, not KB files
		}
		projected = append(projected, in.Node)
	}
	projected, _ = filterTeamInvariant(scopeID, projected, nil)

	filtered := make([]Node, 0, len(projected))
	for _, node := range projected {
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

// Graph implements Source with the same projection order as the reference
// source: team-scope invariant, then ?kinds= node-kind filter, then depth as
// a BFS radius from the graph roots over the remaining subgraph.
func (s *DBSource) Graph(ctx context.Context, scopeID string, depth int, kinds []string) (GraphData, error) {
	if depth <= 0 {
		depth = DefaultGraphDepth
	}
	info, ok, err := s.scopeForRead(ctx, scopeID)
	if err != nil || !ok {
		return GraphData{}, ErrScopeNotFound
	}
	nodesRows, err := s.loadNodes(ctx, info.Kind, info.Owner)
	if err != nil {
		return GraphData{}, err
	}
	edges, err := s.loadEdges(ctx, info.Kind, info.Owner)
	if err != nil {
		return GraphData{}, err
	}
	nodes := make([]Node, 0, len(nodesRows))
	for _, in := range nodesRows {
		nodes = append(nodes, in.Node)
	}
	nodes, edges = filterTeamInvariant(scopeID, nodes, edges)

	// ReMe graph_snapshot is the agent graph authority: S3 files omitted by
	// the snapshot stay in /tree and /content (GraphExclude) but never appear
	// in /graph. Drop edges touching them as well.
	visibleNodes := make([]Node, 0, len(nodes))
	for _, node := range nodes {
		if node.GraphExclude {
			continue
		}
		visibleNodes = append(visibleNodes, node)
	}
	nodes = visibleNodes
	remainingNodes := make(map[string]bool, len(nodes))
	for _, node := range nodes {
		remainingNodes[node.ID] = true
	}
	visibleEdges := make([]Edge, 0, len(edges))
	for _, edge := range edges {
		if remainingNodes[edge.Source] && remainingNodes[edge.Target] {
			visibleEdges = append(visibleEdges, edge)
		}
	}
	edges = visibleEdges

	if len(kinds) > 0 {
		allowed := make(map[string]bool, len(kinds))
		for _, k := range kinds {
			allowed[k] = true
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

// Content implements Source: exact path lookup inside the scope projection
// plus the live body fetch from the backing store.
func (s *DBSource) Content(ctx context.Context, scopeID, path string) (*Node, error) {
	info, ok, err := s.scopeForRead(ctx, scopeID)
	if err != nil || !ok {
		return nil, ErrScopeNotFound
	}
	nodes, err := s.loadNodes(ctx, info.Kind, info.Owner)
	if err != nil {
		return nil, err
	}
	projected := make([]Node, 0, len(nodes))
	for _, in := range nodes {
		projected = append(projected, in.Node)
	}
	projected, _ = filterTeamInvariant(scopeID, projected, nil)
	for i := range projected {
		if projected[i].Virtual || projected[i].Path != path {
			continue
		}
		node := projected[i]
		if err := s.fetchContent(ctx, info, &node); err != nil {
			return nil, err
		}
		return &node, nil
	}
	return nil, ErrNodeNotFound
}

// fetchContent loads the node body from its origin: agent nodes from object
// storage, PC nodes from the artifact detail route. A body fetch failure is
// an error (the route answers 500 internal error), never an empty body.
func (s *DBSource) fetchContent(ctx context.Context, info ScopeInfo, node *Node) error {
	if s.Indexer == nil {
		return nil // metadata-only read: no backing store configured
	}
	if info.Kind == ScopeAgent {
		if s.Indexer.Objects == nil {
			return fmt.Errorf("%w: ReMe object storage is not configured", ErrBackendNotWired)
		}
		key := s.Indexer.StoragePrefix + "agents/" + info.Owner + "/" + node.Path
		body, err := s.Indexer.Objects.GetObject(ctx, key)
		if err != nil {
			return fmt.Errorf("knowledge/db: fetch content %s: %w", key, err)
		}
		node.Content = string(body)
		node.ContentType = "text/markdown"
		return nil
	}

	ref := node.ContentRef
	if s.Indexer.PC == nil {
		return fmt.Errorf("%w: PowerContext probe is not configured", ErrBackendNotWired)
	}
	if ref == nil || ref.Kind != "pc" || ref.ScopeID == "" || ref.Family == "" || ref.ArtifactID == "" {
		return fmt.Errorf("knowledge/db: node %s has no pc content origin in its meta", node.ID)
	}
	item, err := s.Indexer.PC.Artifact(ctx, ref.ScopeID, ref.Family, ref.ArtifactID)
	if err != nil {
		return fmt.Errorf("knowledge/db: fetch pc artifact %s/%s: %w", ref.Family, ref.ArtifactID, err)
	}
	if len(item.Content) == 0 {
		return nil // the artifact carries no content object; empty body is honest
	}
	var str string
	if json.Unmarshal(item.Content, &str) == nil {
		node.Content = str
		node.ContentType = "text/plain"
		return nil
	}
	compact, err := json.Marshal(item.Content)
	if err != nil {
		return fmt.Errorf("knowledge/db: render pc artifact content: %w", err)
	}
	node.Content = string(compact)
	node.ContentType = "application/json"
	return nil
}

// Search implements Source: keyword scoring over label/path plus the
// indexed snippet (DB rows do not persist bodies), the same ranking and
// cap as the reference source. mode=hybrid falls back to keyword with
// degraded=true (no vector index exists).
func (s *DBSource) Search(ctx context.Context, scopeID, query, mode string) (SearchResult, error) {
	info, ok, err := s.scopeForRead(ctx, scopeID)
	if err != nil || !ok {
		return SearchResult{}, ErrScopeNotFound
	}
	nodes, err := s.loadNodes(ctx, info.Kind, info.Owner)
	if err != nil {
		return SearchResult{}, err
	}
	projected := make([]indexedNode, 0, len(nodes))
	for _, in := range nodes {
		if in.Node.Virtual {
			continue // virtual category roots are graph-only
		}
		if kind, _, ok := ParseScope(in.Node.Scope); ok && kind == ScopeHuman && info.Kind == ScopeTeam {
			continue // team-scope invariant on reads too
		}
		projected = append(projected, in)
	}

	needle := strings.ToLower(query)
	hits := make([]Hit, 0, 8)
	for _, in := range projected {
		score := 0.0
		if strings.Contains(strings.ToLower(in.Node.Label), needle) {
			score += 2
		}
		if strings.Contains(strings.ToLower(in.Node.Path), needle) {
			score++
		}
		if strings.Contains(strings.ToLower(in.meta.Snippet), needle) {
			score += 0.5
		}
		if score == 0 {
			continue
		}
		snippet := in.meta.Snippet
		if snippet == "" {
			snippet = snippetOf(in.Node)
		}
		hits = append(hits, Hit{Node: in.Node, Score: score, Snippet: snippet})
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

// Reindex implements Source: delegate to the indexer drop-and-rebuild.
func (s *DBSource) Reindex(ctx context.Context, scopeID string) (ReindexResult, error) {
	if s.Indexer == nil {
		return ReindexResult{}, fmt.Errorf("%w: knowledge indexer is not configured", ErrBackendNotWired)
	}
	_, ok, err := s.Scope(ctx, scopeID)
	if err != nil {
		return ReindexResult{}, err
	}
	if !ok {
		return ReindexResult{}, ErrScopeNotFound
	}
	res, err := s.Indexer.Reindex(ctx, scopeID)
	if err == nil {
		s.recordIndexed(scopeID)
	}
	return res, err
}

// RunAgentIndexer periodically discovers ReMe/QwenPaw agent memory in object
// storage and rebuilds only the agent-scope knowledge projection. It is the
// missing automatic path that lets completed tasks (which already write
// memory/*.md through each runtime) appear in the KB/KG without an operator
// manually registering pc_anchors and calling Reindex. It is read-only with
// respect to business state and never touches human/team/project scopes.
func (s *DBSource) RunAgentIndexer(ctx context.Context, interval time.Duration, log *slog.Logger) {
	if s == nil || s.Indexer == nil || s.Indexer.Objects == nil {
		return
	}
	if interval <= 0 {
		interval = 2 * time.Minute
	}
	if log == nil {
		log = slog.Default()
	}
	run := func() {
		owners, err := s.Indexer.DiscoverAgentOwners(ctx)
		if err != nil {
			log.Warn("knowledge agent discovery failed", "err", err)
			return
		}
		// Include agent scopes that already have rows so a deleted memory set
		// is re-projected to an honest empty scope rather than left stale.
		rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT anchor_id FROM knowledge_nodes WHERE anchor_type = 'agent'`)
		if err == nil {
			for rows.Next() {
				var owner string
				if rows.Scan(&owner) == nil && owner != "" {
					owners = append(owners, owner)
				}
			}
			rows.Close()
		}
		seen := map[string]bool{}
		refreshed := 0
		for _, owner := range owners {
			if seen[owner] {
				continue
			}
			seen[owner] = true
			id := MakeScope(ScopeAgent, owner)
			if !s.ScopeStale(id) {
				continue
			}
			did, err := s.refreshScopeSync(ctx, id)
			if err != nil {
				log.Warn("knowledge agent reindex failed", "owner", owner, "err", err)
				continue
			}
			if did {
				refreshed++
			}
		}
		if refreshed > 0 {
			log.Info("knowledge agent index refreshed", "agents", refreshed)
		}
	}
	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// RunPCIndexer periodically rebuilds the knowledge projection for registered
// PowerContext anchors (human/team/project). It is the PC counterpart of
// RunAgentIndexer: a memory/gateway write registers its anchor and PC
// artifact, and the KB sees it without an operator manually reindexing.
// It never touches agent scopes (those come from ReMe object storage).
func (s *DBSource) RunPCIndexer(ctx context.Context, interval time.Duration, log *slog.Logger) {
	if s == nil || s.Indexer == nil || s.Indexer.PC == nil {
		return
	}
	if interval <= 0 {
		interval = 2 * time.Minute
	}
	if log == nil {
		log = slog.Default()
	}
	run := func() {
		rows, err := s.DB.QueryContext(ctx,
			`SELECT anchor_type, anchor_id FROM pc_anchors WHERE anchor_type IN ('human','team','project')`)
		if err != nil {
			log.Warn("knowledge PC anchor discovery failed", "err", err)
			return
		}
		type scopeRef struct {
			kind  ScopeKind
			owner string
		}
		var refs []scopeRef
		for rows.Next() {
			var kind, owner string
			if rows.Scan(&kind, &owner) != nil || owner == "" {
				continue
			}
			refs = append(refs, scopeRef{kind: ScopeKind(kind), owner: owner})
		}
		rows.Close()
		seen := map[string]bool{}
		refreshed := 0
		for _, ref := range refs {
			id := MakeScope(ref.kind, ref.owner)
			if seen[id] {
				continue
			}
			seen[id] = true
			if !s.ScopeStale(id) {
				continue
			}
			did, err := s.refreshScopeSync(ctx, id)
			if err != nil {
				log.Warn("knowledge PC reindex failed", "scope", id, "err", err)
				continue
			}
			if did {
				refreshed++
			}
		}
		if refreshed > 0 {
			log.Info("knowledge PC index refreshed", "scopes", refreshed)
		}
	}
	// The service starts the PC module in the same process; give its UDS a
	// head start so the first projection does not race module readiness.
	select {
	case <-ctx.Done():
		return
	case <-time.After(15 * time.Second):
	}
	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

// scopeForRead validates and loads the scope for a read route.
func (s *DBSource) scopeForRead(ctx context.Context, scopeID string) (ScopeInfo, bool, error) {
	info, ok, err := s.Scope(ctx, scopeID)
	if err != nil {
		return ScopeInfo{}, false, err
	}
	if ok {
		s.noteAccess(scopeID)
		if s.ScopeStale(scopeID) {
			s.refreshScopeAsync(scopeID)
		}
	}
	return info, ok, nil
}

// loadNodes reads the anchor knowledge_nodes rows (id-ordered by the SQL).
func (s *DBSource) loadNodes(ctx context.Context, kind ScopeKind, owner string) ([]indexedNode, error) {
	scopeID := MakeScope(kind, owner)
	rows, err := s.DB.QueryContext(ctx,
		`SELECT node_id, kind, path, title, version, meta, updated_at
		 FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=?`,
		string(kind), owner)
	if err != nil {
		return nil, fmt.Errorf("knowledge/db: list nodes %s: %w", scopeID, err)
	}
	defer rows.Close()
	var out []indexedNode
	for rows.Next() {
		var (
			nodeID, k, path string
			title           sql.NullString
			ver             sql.NullInt64
			metaRaw         sql.NullString
			updatedAt       time.Time
		)
		if err := rows.Scan(&nodeID, &k, &path, &title, &ver, &metaRaw, &updatedAt); err != nil {
			return nil, fmt.Errorf("knowledge/db: scan node %s: %w", scopeID, err)
		}
		node, meta := nodeFromRow(scopeID, nodeID, k, path, title.String, ver.Int64, metaRaw.String, updatedAt)
		out = append(out, indexedNode{Node: node, meta: meta})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/db: list nodes %s: %w", scopeID, err)
	}
	return out, nil
}

// loadEdges reads the anchor knowledge_edges rows.
func (s *DBSource) loadEdges(ctx context.Context, kind ScopeKind, owner string) ([]Edge, error) {
	scopeID := MakeScope(kind, owner)
	rows, err := s.DB.QueryContext(ctx,
		`SELECT src_id, dst_id, kind FROM knowledge_edges WHERE anchor_type=? AND anchor_id=?`,
		string(kind), owner)
	if err != nil {
		return nil, fmt.Errorf("knowledge/db: list edges %s: %w", scopeID, err)
	}
	defer rows.Close()
	var out []Edge
	for rows.Next() {
		var src, dst, k string
		if err := rows.Scan(&src, &dst, &k); err != nil {
			return nil, fmt.Errorf("knowledge/db: scan edge %s: %w", scopeID, err)
		}
		out = append(out, Edge{Source: src, Target: dst, Kind: k})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("knowledge/db: list edges %s: %w", scopeID, err)
	}
	return out, nil
}
