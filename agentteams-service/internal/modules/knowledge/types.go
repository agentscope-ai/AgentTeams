// Package knowledge implements the Knowledge API: the six frozen routes
// of 1412-02 §4.2 under /api/v1/knowledge, projecting the KB tree and the
// unified KG over the four root anchors (human / team / agent / project).
//
// This slice is the contract and the read-only face. The projection backend
// (PC artifacts/sources for human/team/project, ReMe for agent) and the
// knowledge_nodes/knowledge_edges indexer are NOT wired yet: Source is the
// seam, MemorySource is the deterministic contract reference (fixture
// driven), and UnwiredSource is the honest "PC backend not wired" state
// (503 upstream_unavailable). See README.md for the route table, the
// 1412-02 mapping/differences, and the remaining PC integration gaps.
package knowledge

import (
	"errors"
	"strings"
	"time"
)

// RoutePrefix is the frozen public subtree prefix (1412-02 §4.2). The six
// service-module routes stay byte-identical to the document: only the
// backend moves from the controller to the service.
const RoutePrefix = "/api/v1/knowledge"

// Contract caps. The frozen contract fixes the query parameters but not the
// numeric caps; these are the v1 defensive choices (documented in README).
const (
	// DefaultGraphDepth is the §4.2 default (?depth=2).
	DefaultGraphDepth = 2
	// MaxGraphDepth bounds a single graph response.
	MaxGraphDepth = 5
	// TreePageSize is the tree/list page cap.
	TreePageSize = 200
	// SearchLimit bounds search hits per response.
	SearchLimit = 50
	// MaxQueryLen bounds the search query string.
	MaxQueryLen = 256
)

// ScopeKind is one of the four root anchors (SCOPE-MODEL §1). Subproject is
// a project_node child scope, not a fifth root, and is deferred in v1.
type ScopeKind string

const (
	ScopeHuman   ScopeKind = "human"
	ScopeTeam    ScopeKind = "team"
	ScopeAgent   ScopeKind = "agent"
	ScopeProject ScopeKind = "project"
)

// MakeScope renders the opaque scope id "<kind>:<owner>". The id is a single
// URL path segment: ':' is URL-safe, so /{scope}/graph keeps matching.
func MakeScope(kind ScopeKind, owner string) string { return string(kind) + ":" + owner }

// ParseScope splits and validates a scope id. Owner must be non-empty and
// must not contain '/', '?', '#' or whitespace so the id stays one segment.
func ParseScope(id string) (ScopeKind, string, bool) {
	i := strings.IndexByte(id, ':')
	if i <= 0 || i == len(id)-1 {
		return "", "", false
	}
	kind := ScopeKind(id[:i])
	owner := id[i+1:]
	switch kind {
	case ScopeHuman, ScopeTeam, ScopeAgent, ScopeProject:
	default:
		return "", "", false
	}
	if strings.ContainsAny(owner, "/?#") || strings.ContainsFunc(owner, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		return "", "", false
	}
	return kind, owner, true
}

// KB node kinds (1412 v12 / SCOPE-MODEL §"KB 与 KG 的准确定义") and the
// frozen KG edge kinds (1412-02 §3.1 knowledge_edges + SCOPE-MODEL §6.5).
const (
	KindDocument   = "document"
	KindSource     = "source"
	KindMemory     = "memory"
	KindHandoff    = "handoff"
	KindExperience = "experience"
	KindProfile    = "profile"
	KindTopic      = "topic"
	KindDaily      = "daily"
	KindDigest     = "digest"
	KindSkill      = "skill"

	EdgeWikilink  = "wikilink"
	EdgeSource    = "source"
	EdgeDerived   = "derived_from"
	EdgePromotion = "promotion"
	EdgeReference = "reference"
	EdgeContains  = "contains"
)

// nodeKinds is the accepted ?kinds= vocabulary (comma separated, node kinds).
var nodeKinds = map[string]bool{
	KindDocument: true, KindSource: true, KindMemory: true, KindHandoff: true,
	KindExperience: true, KindProfile: true, KindTopic: true, KindDaily: true,
	KindDigest: true, KindSkill: true,
}

// Errors shared by the Source implementations and the HTTP mapping. Handler
// mapping: ErrScopeNotFound/ErrNodeNotFound -> 404, ErrInvalidCursor -> 400,
// ErrBackendNotWired -> 503 upstream_unavailable.
var (
	ErrScopeNotFound   = errors.New("knowledge: scope not found")
	ErrNodeNotFound    = errors.New("knowledge: node not found")
	ErrInvalidCursor   = errors.New("knowledge: invalid cursor")
	ErrBackendNotWired = errors.New("knowledge: backend not wired")
)

// ScopeInfo is the internal catalog entry: the public scopes projection plus
// the ACL facts used by Policy (never rendered raw to the client).
type ScopeInfo struct {
	ID        string
	Kind      ScopeKind
	Owner     string
	Label     string
	Parent    string
	Team      string   // team owning an agent scope ("" for standalone agents)
	Teams     []string // teams participating in a project scope
	Members   []string // explicit human members (username / mxid / human_uid)
	Stale     bool
	IndexedAt time.Time
}

// Node is one projected KB node (graph / tree / content share the record).
type Node struct {
	ID       string
	Kind     string
	Path     string
	Label    string
	Scope    string // the anchor the node belongs to (human/team/agent/project)
	Virtual  bool
	Resolved bool
	Indexed  bool
	// GraphExclude marks a tree/content node that is not part of the
	// authoritative graph (agent S3 files omitted by ReMe graph_snapshot).
	// It is internal only and never serialized into the frozen API schema.
	GraphExclude bool
	OriginAgent  string
	Group        string
	Content      string
	ContentType  string
	ContentRef   *ContentRef
	UpdatedAt    time.Time
}

// Edge is one directed KG edge. Kind is one of the frozen link kinds.
type Edge struct {
	Source string `json:"source"`
	Target string `json:"target"`
	Kind   string `json:"kind"`
}

// ContentRef mirrors the unified content_ref projection of SCOPE-MODEL §6.5
// (flat v1 form: kind + the owner-specific identity fields). The graph never
// resolves it; an adapter does.
type ContentRef struct {
	Kind       string `json:"kind"` // pc | mfgraph | external
	ScopeID    string `json:"scope_id,omitempty"`
	Family     string `json:"family,omitempty"`
	ArtifactID string `json:"artifact_id,omitempty"`
	Revision   string `json:"revision,omitempty"`
	URI        string `json:"uri,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
}

// Scope is one scopes[] entry: what the dashboard/workbench scope switcher
// needs. capabilities is caller-dependent (reindex only for L1).
type Scope struct {
	ID           string    `json:"id"`
	Kind         ScopeKind `json:"kind"`
	Label        string    `json:"label"`
	Parent       string    `json:"parent,omitempty"`
	Stale        bool      `json:"stale"`
	IndexedAt    string    `json:"indexed_at,omitempty"`
	Capabilities []string  `json:"capabilities"`
}

// ScopesResponse is GET /api/v1/knowledge/scopes.
type ScopesResponse struct {
	Scopes []Scope `json:"scopes"`
}

// GraphNode is the frozen unified node schema of 1412-02 §4.2 (L212). Field
// names are byte-frozen: id, kind, path, label, scope, virtual, resolved,
// indexed, origin_agent.
type GraphNode struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Path        string `json:"path"`
	Label       string `json:"label"`
	Scope       string `json:"scope"`
	Virtual     bool   `json:"virtual"`
	Resolved    bool   `json:"resolved"`
	Indexed     bool   `json:"indexed"`
	OriginAgent string `json:"origin_agent,omitempty"`
}

// GraphResponse is GET /api/v1/knowledge/{scope}/graph.
type GraphResponse struct {
	Scope    string      `json:"scope"`
	Depth    int         `json:"depth"`
	Nodes    []GraphNode `json:"nodes"`
	Edges    []Edge      `json:"edges"`
	Stale    bool        `json:"stale"`
	Degraded bool        `json:"degraded"`
}

// TreeEntry is one tree row: the graph node plus its tree group and mtime.
type TreeEntry struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Path        string `json:"path"`
	Label       string `json:"label"`
	Scope       string `json:"scope"`
	Group       string `json:"group,omitempty"`
	Virtual     bool   `json:"virtual"`
	Resolved    bool   `json:"resolved"`
	Indexed     bool   `json:"indexed"`
	OriginAgent string `json:"origin_agent,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
}

// TreeResponse is GET /api/v1/knowledge/{scope}/tree?group=&cursor=.
type TreeResponse struct {
	Scope      string      `json:"scope"`
	Group      string      `json:"group,omitempty"`
	Nodes      []TreeEntry `json:"nodes"`
	NextCursor string      `json:"next_cursor,omitempty"`
	Stale      bool        `json:"stale"`
	Degraded   bool        `json:"degraded"`
}

// ContentResponse is GET /api/v1/knowledge/{scope}/content?path=.
type ContentResponse struct {
	Scope       string      `json:"scope"`
	Path        string      `json:"path"`
	Node        GraphNode   `json:"node"`
	Content     string      `json:"content"`
	ContentType string      `json:"content_type"`
	ContentRef  *ContentRef `json:"content_ref,omitempty"`
	Revision    string      `json:"revision,omitempty"`
	UpdatedAt   string      `json:"updated_at,omitempty"`
	Stale       bool        `json:"stale"`
	Degraded    bool        `json:"degraded"`
}

// SearchHit is one search hit (node + rank + snippet).
type SearchHit struct {
	Node    GraphNode `json:"node"`
	Score   float64   `json:"score"`
	Snippet string    `json:"snippet"`
}

// SearchResponse is GET /api/v1/knowledge/{scope}/search?q=&mode=.
// degraded=true means keyword-only fallback (vectors unavailable), the
// dashboard-side "degraded" signal of 1412-01 L157.
type SearchResponse struct {
	Scope    string      `json:"scope"`
	Query    string      `json:"q"`
	Mode     string      `json:"mode"`
	Hits     []SearchHit `json:"hits"`
	Total    int         `json:"total"`
	Degraded bool        `json:"degraded"`
	Stale    bool        `json:"stale"`
}

// ReindexResponse is POST /api/v1/knowledge/{scope}/reindex. The v1 call is
// synchronous and idempotent: an unchanged projection returns the same
// version with changed=false. The async job/id (1412-02 §4.4 style) is
// deferred until the real indexer lands.
type ReindexResponse struct {
	Scope     string `json:"scope"`
	Status    string `json:"status"`
	Nodes     int    `json:"nodes"`
	Edges     int    `json:"edges"`
	Version   string `json:"version"`
	IndexedAt string `json:"indexed_at,omitempty"`
	Changed   bool   `json:"changed"`
}
