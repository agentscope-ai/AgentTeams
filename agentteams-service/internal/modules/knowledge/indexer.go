package knowledge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// indexer.go is the projection builder: it turns the two backing
// sources into one anchor knowledge_nodes/knowledge_edges rows.

//   - agent:*  scopes read ReMe markdown files (memory/**, digest/**) from
//     the shared object storage (agents/<agent>/... layout);
//   - human/team/project scopes read the PowerContext artifact collections
//     through the service own internal proxy face (PCProbe).

// The rebuild is a synchronous, idempotent drop-and-rebuild of the scope
// rows in one ops-schema transaction (Reindex). Honesty rules: a backing
// source that is configured but fails to read or probe aborts the build
// with an error before rewriteScope, so the previously indexed rows are
// preserved; a backing source that is not configured at all fails Reindex
// with ErrBackendNotWired (503), because rebuilding to zero would delete
// previously indexed rows. A partial projection is never treated as
// authoritative.

// pcFamilyKind maps PowerContext artifact families onto KB node kinds.
// Families without a mapping are not projected (honest gap, documented in
// the module README).
var pcFamilyKind = map[string]string{
	"profile":       KindProfile,
	"handoff":       KindHandoff,
	"experience":    KindExperience,
	"skill":         KindSkill,
	"prompt":        KindDocument,
	"atomic-memory": KindMemory,
	"topic-memory":  KindTopic,
}

// pcProbeFamilies is the fixed family set the PC projection reads, in
// deterministic order.
var pcProbeFamilies = []string{
	"profile", "handoff", "experience", "skill", "prompt", "atomic-memory", "topic-memory",
}

const maxPCPagesPerFamily = 100 // guard against runaway cursor loops

// objectStore is the seam the indexer reads ReMe agent files through.
// S3Store implements it; tests inject fakes.
type objectStore interface {
	ListObjects(ctx context.Context, prefix string) ([]S3Object, error)
	GetObject(ctx context.Context, key string) ([]byte, error)
}

// Indexer builds one scope KB projection and rewrites the scope rows in
// the ops schema.
type Indexer struct {
	// DB is the ops-pool handle: rebuild transaction plus pc_anchors reads.
	DB *sql.DB
	// Objects is the ReMe agent file store (nil = agent projection
	// unavailable).
	Objects objectStore
	// Bucket is the object-store bucket name (for s3:// content refs).
	Bucket string
	// PC is the PowerContext proxy reader (nil = PC projection unavailable).
	PC PCProbe
	// Graph is the agent graph authority (ReMe graph_snapshot). Nil or a
	// failed call falls back to the S3 Markdown wikilink extraction.
	Graph GraphSnapshotSource
	// StoragePrefix optionally prefixes the agents/<owner>/... keys inside
	// the bucket.
	StoragePrefix string
	// Log is optional.
	Log *slog.Logger
	// Now is injectable.
	Now func() time.Time
}

// nodeMeta is the indexer JSON payload stored in knowledge_nodes.meta. It
// carries everything the read path needs to reconstruct the exact Node the
// projection was built with (content origin, search snippet, tree group,
// origin agent), so DB rows render deterministically.
type nodeMeta struct {
	URI          string `json:"uri,omitempty"` // s3://<bucket>/<key>
	SHA256       string `json:"sha256,omitempty"`
	SizeBytes    int64  `json:"size_bytes,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
	Snippet      string `json:"snippet,omitempty"`
	NodeScope    string `json:"node_scope,omitempty"` // the node own scope identity (team-invariant input)
	Group        string `json:"group,omitempty"`
	OriginAgent  string `json:"origin_agent,omitempty"`
	PcScopeID    string `json:"pc_scope_id,omitempty"`
	Family       string `json:"family,omitempty"`
	ArtifactID   string `json:"artifact_id,omitempty"`
	Revision     int64  `json:"revision,omitempty"`
	// Graph provenance / membership (agent scopes). GraphSource is
	// "reme-graph-snapshot" or "s3-wikilink"; GraphExclude keeps a tree-only
	// S3 node out of the authoritative graph; Virtual/Unresolved/NotIndexed
	// preserve the graph-only node flags across DB round-trips.
	GraphSource  string `json:"graph_source,omitempty"`
	GraphExclude bool   `json:"graph_exclude,omitempty"`
	Virtual      bool   `json:"virtual,omitempty"`
	Unresolved   bool   `json:"unresolved,omitempty"`
	NotIndexed   bool   `json:"not_indexed,omitempty"`
}

// builtNode is one projection node plus its meta column payload.
type builtNode struct {
	node    Node
	version int64
	meta    string
}

var (
	wikilinkPattern  = regexp.MustCompile(`\[\[([^\[\]]+?)\]\]`)
	sourceRefPattern = regexp.MustCompile(`(?im)^[ 	]*(?:sources?|来源|引用来源)[ 	]*[:：][ 	]*(.+)$`)
	// dailySegPattern matches a YYYY-MM-DD calendar segment (a date dir, or
	// the date-named stem of a ReMe daily note such as 2026-11-19.md).
	dailySegPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// maxAgentPathSegments bounds how deep the agent file walk treats a path as
// a ReMe knowledge file (defense against pathological keys).
const maxAgentPathSegments = 16

func (ix *Indexer) now() time.Time {
	if ix.Now != nil {
		return ix.Now().UTC()
	}
	return time.Now().UTC()
}

func (ix *Indexer) logf(msg string, kv ...any) {
	if ix.Log != nil {
		ix.Log.Warn(msg, kv...)
	}
}

// Reindex synchronously drop-and-rebuilds scopeID projection. The result
// reports the rebuilt counts, the projection version, the stamp and
// whether the projection content actually changed.
func (ix *Indexer) Reindex(ctx context.Context, scopeID string) (ReindexResult, error) {
	kind, owner, ok := ParseScope(scopeID)
	if !ok {
		return ReindexResult{}, fmt.Errorf("knowledge/indexer: invalid scope id %q", scopeID)
	}

	oldNodes, oldEdges, err := ix.loadProjection(ctx, kind, owner)
	if err != nil {
		return ReindexResult{}, err
	}
	oldVersion := versionOf(scopeID, oldNodes, oldEdges)

	built, edges, err := ix.buildProjection(ctx, kind, owner)
	if err != nil {
		return ReindexResult{}, err
	}

	// Team-scope invariant at BUILD time (the read path re-enforces it):
	// a team projection never carries human:* nodes or edges touching them.
	// The filtered set is what gets hashed AND written, so the stored rows
	// and the projection version always agree.
	built, edges = applyTeamInvariant(scopeID, built, edges)

	nodes := nodesOf(built)
	version := versionOf(scopeID, nodes, edges)
	changed := version != oldVersion

	if err := ix.rewriteScope(ctx, kind, owner, built, edges); err != nil {
		return ReindexResult{}, err
	}
	return ReindexResult{
		Nodes: len(nodes), Edges: len(edges), Version: version,
		IndexedAt: ix.now(), Changed: changed,
	}, nil
}

// buildProjection assembles the scope nodes + edges from the backing source.
func (ix *Indexer) buildProjection(ctx context.Context, kind ScopeKind, owner string) ([]builtNode, []Edge, error) {
	switch kind {
	case ScopeAgent:
		return ix.agentProjection(ctx, owner)
	case ScopeHuman, ScopeTeam, ScopeProject:
		return ix.pcProjection(ctx, kind, owner)
	}
	return nil, nil, fmt.Errorf("knowledge/indexer: unsupported scope kind %q", kind)
}

// agentProjection enumerates the owner ReMe markdown files from object
// storage. Path semantics: the scope root is agents/<owner>/ (plus the
// configured storage prefix), and node paths are relative to that root
// (memory/2026-11-17.md, digest/weekly.md).
func (ix *Indexer) agentProjection(ctx context.Context, owner string) ([]builtNode, []Edge, error) {
	if ix.Objects == nil {
		return nil, nil, fmt.Errorf("%w: ReMe object storage is not configured (AGENTTEAMS_SERVICE_KNOWLEDGE_S3_*)", ErrBackendNotWired)
	}
	scopeID := MakeScope(ScopeAgent, owner)
	scopeRoot := ix.StoragePrefix + "agents/" + owner + "/"
	objects, err := ix.collectAgentObjects(ctx, scopeRoot)
	if err != nil {
		return nil, nil, err
	}

	now := ix.now()
	built := make([]builtNode, 0, len(objects))
	bodies := make(map[string]string, len(objects))
	for _, obj := range objects {
		rel, ok := strings.CutPrefix(obj.Key, scopeRoot)
		if !ok || !strings.HasSuffix(rel, ".md") {
			continue
		}
		body, err := ix.Objects.GetObject(ctx, obj.Key)
		if err != nil {
			ix.logf("agent file read failed; aborting projection", "owner", owner, "key", obj.Key, "err", err)
			return nil, nil, fmt.Errorf("knowledge/indexer: read agent file %s: %w", obj.Key, err)
		}
		text := string(body)
		bodies[rel] = text
		title := firstHeading(text)
		if title == "" {
			title = strings.TrimSuffix(filepath.Base(rel), ".md")
		}
		updatedAt := obj.LastModified
		if updatedAt.IsZero() {
			updatedAt = now
		}
		sum := sha256.Sum256(body)
		uri := "s3://" + ix.Bucket + "/" + obj.Key
		m := nodeMeta{
			URI:          uri,
			SHA256:       hex.EncodeToString(sum[:]),
			SizeBytes:    obj.Size,
			LastModified: updatedAt.Format(time.RFC3339),
			Snippet:      snippetOf(Node{Content: text, Label: title}),
			NodeScope:    scopeID,
			Group:        agentGroupOf(rel),
			OriginAgent:  owner,
		}
		metaJSON, _ := json.Marshal(m)
		built = append(built, builtNode{
			meta: string(metaJSON),
			node: Node{
				ID:          rel,
				Kind:        agentKindOf(rel),
				Path:        rel,
				Label:       title,
				Scope:       scopeID,
				Group:       m.Group,
				OriginAgent: owner,
				Resolved:    true,
				Indexed:     true,
				ContentType: "text/markdown",
				ContentRef:  &ContentRef{Kind: "external", URI: uri, SHA256: m.SHA256},
				UpdatedAt:   updatedAt,
			},
		})
	}

	var edges []Edge
	snapshotApplied := false
	if len(built) > 0 && ix.Graph != nil {
		snapshot, err := ix.Graph.GraphSnapshot(ctx, owner)
		if err != nil {
			ix.logf("reme graph snapshot unavailable; falling back to S3 wikilink extraction",
				"owner", owner, "err", err)
		} else {
			built, edges = ix.applyReMeGraphSnapshot(owner, scopeID, now, built, snapshot)
			snapshotApplied = true
		}
	}
	if !snapshotApplied {
		for i := range built {
			setBuiltNodeGraphMeta(&built[i], graphSourceS3Wikilink, false)
		}
		edges = ix.agentEdges(built, bodies)
	}
	sort.Slice(built, func(i, j int) bool { return built[i].node.ID < built[j].node.ID })
	sortNodesAndEdges(scopeID, nodesOf(built), edges)
	return built, edges, nil
}

// agentGroupOf chooses the stable KB group for an agent markdown path. The
// live QwenPaw layout is agents/<w>/.qwenpaw/workspaces/default/memory/...;
// its top segment ".qwenpaw" is an internal directory, not a useful KB group.
// Prefer the first memory/digest segment, otherwise the first path segment.
func agentGroupOf(rel string) string {
	segs := strings.Split(rel, "/")
	for _, seg := range segs {
		if seg == "memory" || seg == "digest" {
			return seg
		}
	}
	if len(segs) > 1 {
		return segs[0]
	}
	return ""
}

// DiscoverAgentOwners lists the agent scope owners that currently have
// memory/digest markdown in the shared object store. It is used by the
// service-side background indexer so agent KB scopes do not require a
// manual, pre-registered pc_anchors row (QwenPaw/ReMe memory is file-based).
func (ix *Indexer) DiscoverAgentOwners(ctx context.Context) ([]string, error) {
	if ix.Objects == nil {
		return nil, fmt.Errorf("%w: ReMe object storage is not configured (AGENTTEAMS_SERVICE_KNOWLEDGE_S3_*)", ErrBackendNotWired)
	}
	prefix := ix.StoragePrefix + "agents/"
	objects, err := ix.Objects.ListObjects(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("knowledge/indexer: list agent roots: %w", err)
	}
	owners := map[string]bool{}
	for _, obj := range objects {
		rel, ok := strings.CutPrefix(obj.Key, prefix)
		if !ok || !strings.HasSuffix(rel, ".md") {
			continue
		}
		owner, path, ok := strings.Cut(rel, "/")
		if !ok || owner == "" || path == "" {
			continue
		}
		if agentPathExcluded(path) || !agentPathSelected(path) {
			continue
		}
		owners[owner] = true
	}
	out := make([]string, 0, len(owners))
	for owner := range owners {
		out = append(out, owner)
	}
	sort.Strings(out)
	return out, nil
}

func (ix *Indexer) collectAgentObjects(ctx context.Context, scopeRoot string) ([]S3Object, error) {
	objects, err := ix.Objects.ListObjects(ctx, scopeRoot)
	if err != nil {
		return nil, fmt.Errorf("knowledge/indexer: list agent scope root: %w", err)
	}
	kept := make([]S3Object, 0, len(objects))
	for _, o := range objects {
		rel, ok := strings.CutPrefix(o.Key, scopeRoot)
		if !ok || !strings.HasSuffix(rel, ".md") {
			continue
		}
		if agentPathExcluded(rel) {
			continue
		}
		if !agentPathSelected(rel) {
			continue
		}
		kept = append(kept, o)
	}
	return kept, nil
}

// agentPathSelected reports whether a scope-root-relative path is a ReMe
// memory/digest markdown file: any *.md whose path contains a directory
// segment named "memory" or "digest". This picks up both the spec layout
// (agents/<w>/memory/**/*.md) and the QwenPaw agent-home layout used on
// live deployments (agents/<w>/.qwenpaw/workspaces/default/memory/**).
func agentPathSelected(rel string) bool {
	segs := strings.Split(rel, "/")
	if len(segs) > maxAgentPathSegments {
		return false
	}
	for i := 0; i < len(segs)-1; i++ { // the last segment is the file name
		if segs[i] == "memory" || segs[i] == "digest" {
			return true
		}
	}
	return false
}

// agentPathExcluded keeps secrets, databases and harness internals out of
// the projection (live d41 inventory: .qwenpaw.secret holds credentials,
// *.db/-shm/-wal are ReMe sqlite state, plugins/ and governance/ are not
// KB content).
func agentPathExcluded(rel string) bool {
	for _, banned := range []string{".qwenpaw.secret", ".mc.bin", "plugins/", "governance/"} {
		if strings.Contains(rel, banned) {
			return true
		}
	}
	for _, suffix := range []string{".db", ".db-shm", ".db-wal"} {
		if strings.HasSuffix(rel, suffix) {
			return true
		}
	}
	return false
}

// agentKindOf maps a scope-root-relative markdown path to a KB node kind:
// digest/** is a digest; under memory/, a daily note is a date-NAMED file
// (memory/2026-11-19.md) or a file under a date directory (the ReMe
// "Memory as File" daily convention, also memory/2026-11-19/notes.md); the
// other memory files are memory notes.
func agentKindOf(relPath string) string {
	segs := strings.Split(relPath, "/")
	seenMemory := false
	for i, seg := range segs {
		switch {
		case seg == "digest":
			return KindDigest
		case seg == "memory":
			seenMemory = true
		default:
			if !seenMemory {
				continue
			}
			name := seg
			if i == len(segs)-1 {
				name = strings.TrimSuffix(seg, ".md")
			}
			if dailySegPattern.MatchString(name) {
				return KindDaily
			}
		}
	}
	return KindMemory
}

// agentEdges extracts [[wikilink]] edges and explicit source-reference
// edges from the agent markdown bodies. Both resolve inside the scope
// indexed set only (exact path, then path+".md", then basename, then
// title); dangling references are dropped, never invented.
func (ix *Indexer) agentEdges(built []builtNode, bodies map[string]string) []Edge {
	byPath := make(map[string]string, len(built))
	byBasename := make(map[string]string, len(built))
	byTitle := make(map[string]string, len(built))
	for _, bn := range built {
		byPath[bn.node.Path] = bn.node.ID
		// QwenPaw's ReMe notes use links relative to the memory root
		// (`[[memory/2026-12-14/note.md]]`) while the stored node path is
		// under `.qwenpaw/workspaces/default/`. Register both spellings so
		// those real notes produce KG edges instead of dangling links.
		if rel, ok := strings.CutPrefix(bn.node.Path, ".qwenpaw/workspaces/default/"); ok {
			byPath[rel] = bn.node.ID
		}
		base := strings.TrimSuffix(filepath.Base(bn.node.Path), ".md")
		if byBasename[base] == "" {
			byBasename[base] = bn.node.ID
		}
		if bn.node.Label != "" && byTitle[bn.node.Label] == "" {
			byTitle[bn.node.Label] = bn.node.ID
		}
	}
	resolve := func(target string) (string, bool) {
		target = strings.TrimSpace(target)
		if i := strings.IndexByte(target, '|'); i >= 0 {
			target = strings.TrimSpace(target[:i])
		}
		if target == "" {
			return "", false
		}
		if id, ok := byPath[target]; ok {
			return id, true
		}
		if id, ok := byPath[target+".md"]; ok {
			return id, true
		}
		if id, ok := byBasename[target]; ok {
			return id, true
		}
		return byTitle[target], byTitle[target] != ""
	}

	var edges []Edge
	seen := map[string]bool{}
	add := func(source, target, kind string) {
		if source == target {
			return // no self-loops
		}
		key := source + "->" + target + ":" + kind
		if seen[key] {
			return
		}
		seen[key] = true
		edges = append(edges, Edge{Source: source, Target: target, Kind: kind})
	}
	for _, bn := range built {
		text := bodies[bn.node.Path]
		for _, m := range wikilinkPattern.FindAllStringSubmatch(text, -1) {
			if targetID, ok := resolve(m[1]); ok {
				add(bn.node.ID, targetID, EdgeWikilink)
			}
		}
		for _, m := range sourceRefPattern.FindAllStringSubmatch(text, -1) {
			if targetID, ok := resolve(m[1]); ok {
				add(bn.node.ID, targetID, EdgeSource)
			}
		}
	}
	return edges
}

// pcProjection reads the scope registered PowerContext artifact collections
// through the probe. Honesty rules: no pc_anchors row = no backing, empty
// projection; a configured probe that fails (unreachable/HTTP error) aborts
// the projection with an error so Reindex leaves the previously indexed rows
// untouched; the probe not configured at all = ErrBackendNotWired (a rebuild
// to zero would delete previously indexed rows).
func (ix *Indexer) pcProjection(ctx context.Context, kind ScopeKind, owner string) ([]builtNode, []Edge, error) {
	scopeID := MakeScope(kind, owner)
	pcScopeID, ok, err := ix.lookupPCScopeID(ctx, kind, owner)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		// No anchor registration: the scope has no PowerContext backing.
		// Honest answer is an empty projection; the scope still shows in
		// Scopes() when it has anchor rows, indexed or not.
		return nil, nil, nil
	}
	if ix.PC == nil {
		return nil, nil, fmt.Errorf("%w: PowerContext probe is not configured", ErrBackendNotWired)
	}

	now := ix.now()
	var built []builtNode
	var edges []Edge
	indexed := map[string]bool{}
	type pcItemKey struct {
		family     string
		artifactID string
	}
	items := map[pcItemKey]pcArtifactItem{}

	for _, family := range pcProbeFamilies {
		if _, ok := pcFamilyKind[family]; !ok {
			continue // future family without a KB mapping: not projected
		}
		cursor := ""
		for page := 0; page < maxPCPagesPerFamily; page++ {
			var pageItems []pcArtifactItem
			var next string
			var err error
			if family == "atomic-memory" {
				// The generic artifact collection route has no lifecycle
				// state filter and lists forgotten (tombstoned) records,
				// which would stay visible in the KB forever after a
				// forget. The atomic-memory list with states=["active"]
				// is the same enumeration the memory face uses for its
				// entries endpoint, so the KB projection shows exactly
				// the entries a caller of that face would see.
				recs, nc, err := ix.PC.ListActiveMemories(ctx, pcScopeID, cursor)
				if err != nil {
					ix.logf("powercontext atomic-memory list failed; aborting projection",
						"scope", scopeID, "family", family, "err", err)
					return nil, nil, fmt.Errorf("knowledge/indexer: probe powercontext family %s: %w", family, err)
				}
				for _, rec := range recs {
					// Defense in depth: PC already filters server-side,
					// but a record in a non-active state must never be
					// projected.
					if rec.State != "" && rec.State != "active" {
						continue
					}
					pageItems = append(pageItems, pcArtifactItem{
						ArtifactID: rec.Artifact.ArtifactID,
						Revision:   rec.Artifact.Revision,
					})
				}
				next = nc
			} else {
				pageItems, next, err = ix.PC.ArtifactPage(ctx, pcScopeID, family, cursor)
				if err != nil {
					ix.logf("powercontext probe failed; aborting projection",
						"scope", scopeID, "family", family, "err", err)
					return nil, nil, fmt.Errorf("knowledge/indexer: probe powercontext family %s: %w", family, err)
				}
			}
			for _, item := range pageItems {
				if item.ArtifactID == "" {
					continue
				}
				k := pcItemKey{family: family, artifactID: item.ArtifactID}
				if _, dup := items[k]; dup {
					continue
				}
				items[k] = item
			}
			if next == "" {
				break
			}
			cursor = next
		}
	}

	// Deterministic node order: family set order, then artifact id.
	type sortedItem struct {
		family     string
		artifactID string
		item       pcArtifactItem
	}
	sorted := make([]sortedItem, 0, len(items))
	for _, family := range pcProbeFamilies {
		for k, item := range items {
			if k.family != family {
				continue
			}
			sorted = append(sorted, sortedItem{family: family, artifactID: k.artifactID, item: item})
		}
	}
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].family != sorted[j].family {
			return familyOrder(sorted[i].family) < familyOrder(sorted[j].family)
		}
		return sorted[i].artifactID < sorted[j].artifactID
	})

	for _, si := range sorted {
		item := si.item
		kbKind := pcFamilyKind[si.family]
		nodeID := si.family + "/" + item.ArtifactID
		title := item.ArtifactID
		if item.Title != nil && *item.Title != "" {
			title = *item.Title
		}
		updatedAt := now
		if item.PublishedAt != nil {
			updatedAt = item.PublishedAt.UTC()
		}
		m := nodeMeta{PcScopeID: pcScopeID, Family: si.family, ArtifactID: item.ArtifactID, Revision: item.Revision, Group: si.family, NodeScope: scopeID}
		metaJSON, _ := json.Marshal(m)
		ref := &ContentRef{Kind: "pc", ScopeID: pcScopeID, Family: si.family, ArtifactID: item.ArtifactID}
		if item.Revision > 0 {
			ref.Revision = strconv.FormatInt(item.Revision, 10)
		}
		built = append(built, builtNode{
			version: item.Revision,
			meta:    string(metaJSON),
			node: Node{
				ID:          nodeID,
				Kind:        kbKind,
				Path:        nodeID,
				Label:       title,
				Scope:       scopeID,
				Group:       si.family,
				Resolved:    true,
				Indexed:     true,
				ContentType: "application/json",
				ContentRef:  ref,
				UpdatedAt:   updatedAt,
			},
		})
		indexed[nodeID] = true
	}

	// Artifact references between indexed artifacts become reference
	// edges; source references (sources[]) point at nodes this projection
	// does not index (the PC /sources listing is not proxied), so they are
	// dropped by construction.
	for _, si := range sorted {
		sourceID := si.family + "/" + si.item.ArtifactID
		for _, ref := range si.item.Artifacts {
			targetID := ref.Family + "/" + ref.ArtifactID
			if indexed[targetID] {
				edges = append(edges, Edge{Source: sourceID, Target: targetID, Kind: EdgeReference})
			}
		}
	}

	nodes := nodesOf(built)
	sortNodesAndEdges(scopeID, nodes, edges)
	return built, edges, nil
}

func familyOrder(family string) int {
	for i, f := range pcProbeFamilies {
		if f == family {
			return i
		}
	}
	return len(pcProbeFamilies)
}

// lookupPCScopeID reads the anchor registration from pc_anchors.
func (ix *Indexer) lookupPCScopeID(ctx context.Context, kind ScopeKind, owner string) (string, bool, error) {
	var pcScopeID string
	err := ix.DB.QueryRowContext(ctx,
		`SELECT pc_scope_id FROM pc_anchors WHERE anchor_type=? AND anchor_id=?`,
		string(kind), owner).Scan(&pcScopeID)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("knowledge/indexer: lookup pc anchor %s:%s: %w", kind, owner, err)
	}
	return pcScopeID, true, nil
}

// loadProjection reads the scope current rows as Nodes/Edges (the input of
// the pre-rebuild version hash).
func (ix *Indexer) loadProjection(ctx context.Context, kind ScopeKind, owner string) ([]Node, []Edge, error) {
	scopeID := MakeScope(kind, owner)
	rows, err := ix.DB.QueryContext(ctx,
		`SELECT node_id, kind, path, title, version, meta, updated_at
	 FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=?`,
		string(kind), owner)
	if err != nil {
		return nil, nil, fmt.Errorf("knowledge/indexer: load projection nodes: %w", err)
	}
	defer rows.Close()
	var nodes []Node
	for rows.Next() {
		var (
			nodeID, k, path string
			title           sql.NullString
			ver             sql.NullInt64
			metaRaw         sql.NullString
			updatedAt       time.Time
		)
		if err := rows.Scan(&nodeID, &k, &path, &title, &ver, &metaRaw, &updatedAt); err != nil {
			return nil, nil, fmt.Errorf("knowledge/indexer: scan knowledge node: %w", err)
		}
		node, _ := nodeFromRow(scopeID, nodeID, k, path, title.String, ver.Int64, metaRaw.String, updatedAt)
		nodes = append(nodes, node)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("knowledge/indexer: load projection nodes: %w", err)
	}

	edgeRows, err := ix.DB.QueryContext(ctx,
		`SELECT src_id, dst_id, kind FROM knowledge_edges WHERE anchor_type=? AND anchor_id=?`,
		string(kind), owner)
	if err != nil {
		return nil, nil, fmt.Errorf("knowledge/indexer: load projection edges: %w", err)
	}
	defer edgeRows.Close()
	var edges []Edge
	for edgeRows.Next() {
		var src, dst, k string
		if err := edgeRows.Scan(&src, &dst, &k); err != nil {
			return nil, nil, fmt.Errorf("knowledge/indexer: scan knowledge edge: %w", err)
		}
		edges = append(edges, Edge{Source: src, Target: dst, Kind: k})
	}
	if err := edgeRows.Err(); err != nil {
		return nil, nil, fmt.Errorf("knowledge/indexer: load projection edges: %w", err)
	}
	return nodes, edges, nil
}

// rewriteScope drop-and-rebuilds the scope rows in one transaction.
func (ix *Indexer) rewriteScope(ctx context.Context, kind ScopeKind, owner string, built []builtNode, edges []Edge) error {
	tx, err := ix.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("knowledge/indexer: begin rebuild transaction: %w", err)
	}
	rollback := func(cause error) error {
		if rbErr := tx.Rollback(); rbErr != nil {
			return fmt.Errorf("%w (rollback: %v)", cause, rbErr)
		}
		return cause
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=?`,
		string(kind), owner); err != nil {
		return rollback(fmt.Errorf("knowledge/indexer: delete nodes: %w", err))
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM knowledge_edges WHERE anchor_type=? AND anchor_id=?`,
		string(kind), owner); err != nil {
		return rollback(fmt.Errorf("knowledge/indexer: delete edges: %w", err))
	}
	for _, bn := range built {
		if err := insertNodeTx(ctx, tx, kind, owner, bn); err != nil {
			return rollback(err)
		}
	}
	for _, e := range edges {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO knowledge_edges (anchor_type, anchor_id, src_id, dst_id, kind) VALUES (?, ?, ?, ?, ?)
		 ON DUPLICATE KEY UPDATE kind=VALUES(kind)`,
			string(kind), owner, e.Source, e.Target, e.Kind); err != nil {
			return rollback(fmt.Errorf("knowledge/indexer: insert edge %s->%s: %w", e.Source, e.Target, err))
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("knowledge/indexer: commit rebuild: %w", err)
	}
	return nil
}

func insertNodeTx(ctx context.Context, tx *sql.Tx, kind ScopeKind, owner string, bn builtNode) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO knowledge_nodes
	   (anchor_type, anchor_id, node_id, kind, path, title, version, meta, updated_at)
	   VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, 0), NULLIF(?, ''), ?)
	   ON DUPLICATE KEY UPDATE kind=VALUES(kind), path=VALUES(path), title=VALUES(title),
	    version=VALUES(version), meta=VALUES(meta), updated_at=VALUES(updated_at)`,
		string(kind), owner, bn.node.ID, bn.node.Kind, bn.node.Path, bn.node.Label,
		bn.version, bn.meta, bn.node.UpdatedAt)
	if err != nil {
		return fmt.Errorf("knowledge/indexer: insert node %s: %w", bn.node.ID, err)
	}
	return nil
}

// nodeFromRow converts one knowledge_nodes row into the Node the read path
// serves. The conversion convention is shared by the indexer version
// comparison and DBSource, so a rebuild over unchanged data reproduces the
// same projection hash.
func nodeFromRow(scopeID, nodeID, kindStr, path, title string, version int64, metaRaw string, updatedAt time.Time) (Node, nodeMeta) {
	_ = version
	node := Node{
		ID:        nodeID,
		Kind:      kindStr,
		Path:      path,
		Label:     title,
		Scope:     scopeID,
		Resolved:  true,
		Indexed:   true,
		UpdatedAt: updatedAt,
	}
	if node.Label == "" {
		node.Label = nodeID
	}
	var m nodeMeta
	if metaRaw != "" && json.Unmarshal([]byte(metaRaw), &m) == nil {
		if m.NodeScope != "" {
			node.Scope = m.NodeScope
		}
		node.Group = m.Group
		node.OriginAgent = m.OriginAgent
		node.Virtual = m.Virtual
		node.GraphExclude = m.GraphExclude
		if m.Unresolved {
			node.Resolved = false
		}
		if m.NotIndexed {
			node.Indexed = false
		}
		switch {
		case m.URI != "":
			node.ContentRef = &ContentRef{Kind: "external", URI: m.URI, SHA256: m.SHA256}
			node.ContentType = "text/markdown"
		case m.PcScopeID != "":
			ref := &ContentRef{Kind: "pc", ScopeID: m.PcScopeID, Family: m.Family, ArtifactID: m.ArtifactID}
			if m.Revision > 0 {
				ref.Revision = strconv.FormatInt(m.Revision, 10)
			}
			node.ContentRef = ref
			node.ContentType = "application/json"
		}
	}
	return node, m
}

// applyTeamInvariant drops human:* nodes (and the edges touching them) from
// a team-scope projection at BUILD time. Non-team scopes pass through
// untouched. The surviving builtNodes keep their meta payload, so the rows
// written are exactly the nodes hashed into the projection version.
func applyTeamInvariant(scopeID string, built []builtNode, edges []Edge) ([]builtNode, []Edge) {
	nodes, filteredEdges := filterTeamInvariant(scopeID, nodesOf(built), edges)
	keep := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		keep[n.ID] = true
	}
	out := make([]builtNode, 0, len(built))
	for _, bn := range built {
		if keep[bn.node.ID] {
			out = append(out, bn)
		}
	}
	return out, filteredEdges
}

// filterTeamInvariant enforces the hard scope invariant at BUILD time (the
// read path enforces it again — defense in depth): a team scope projection
// never carries human:* nodes or edges touching them.
func filterTeamInvariant(scopeID string, nodes []Node, edges []Edge) ([]Node, []Edge) {
	if !strings.HasPrefix(scopeID, string(ScopeTeam)+":") {
		return nodes, edges
	}
	kept := make([]Node, 0, len(nodes))
	hidden := map[string]bool{}
	for _, node := range nodes {
		if kind, _, ok := ParseScope(node.Scope); ok && kind == ScopeHuman {
			hidden[node.ID] = true
			continue
		}
		kept = append(kept, node)
	}
	keptEdges := make([]Edge, 0, len(edges))
	for _, e := range edges {
		if hidden[e.Source] || hidden[e.Target] {
			continue
		}
		keptEdges = append(keptEdges, e)
	}
	return kept, keptEdges
}

// sortNodesAndEdges applies the deterministic projection order (nodes by
// id, edges by source/target/kind) shared by both projections.
func sortNodesAndEdges(_ string, nodes []Node, edges []Edge) {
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
}

func nodesOf(built []builtNode) []Node {
	nodes := make([]Node, 0, len(built))
	for _, bn := range built {
		nodes = append(nodes, bn.node)
	}
	return nodes
}

// topSegment is the first path segment (the tree group).
func topSegment(relPath string) string {
	if i := strings.IndexByte(relPath, '/'); i > 0 {
		return relPath[:i]
	}
	return ""
}

// firstHeading returns the first markdown H1 of body, trimmed.
func firstHeading(body string) string {
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "# "))
		}
	}
	return ""
}
