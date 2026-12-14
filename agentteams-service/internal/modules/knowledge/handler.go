package knowledge

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

// Handler serves the six frozen Knowledge routes (1412-02 §4.2):
//
//	GET  /api/v1/knowledge/scopes
//	GET  /api/v1/knowledge/{scope}/tree?group=&cursor=
//	GET  /api/v1/knowledge/{scope}/graph?depth=2&kinds=
//	GET  /api/v1/knowledge/{scope}/content?path=
//	GET  /api/v1/knowledge/{scope}/search?q=&mode=keyword|hybrid
//	POST /api/v1/knowledge/{scope}/reindex
//
// All routes sit behind the Entry/api identity middleware (same bearer chain
// as the other public /api/v1 routes), so a caller is always an
// authenticated CallerIdentity; the handler applies Policy and hides
// unauthorized scopes as 404.
type Handler struct {
	// Source is the projection backend. Required.
	Source Source
	// Log is optional; nil falls back to slog.Default().
	Log *slog.Logger
	// Policy is the ACL predicate; the zero value is the frozen policy.
	Policy Policy
}

// Register mounts the six routes on mux (tests and any caller with its own
// ServeMux). cmd/agentteams-service mounts them under the authenticated
// public face instead.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.Handle("GET "+RoutePrefix+"/scopes", h.ScopesHTTP())
	mux.Handle("GET "+RoutePrefix+"/{scope}/tree", h.TreeHTTP())
	mux.Handle("GET "+RoutePrefix+"/{scope}/graph", h.GraphHTTP())
	mux.Handle("GET "+RoutePrefix+"/{scope}/content", h.ContentHTTP())
	mux.Handle("GET "+RoutePrefix+"/{scope}/search", h.SearchHTTP())
	mux.Handle("POST "+RoutePrefix+"/{scope}/reindex", h.ReindexHTTP())
}

// ScopesHTTP is GET /api/v1/knowledge/scopes.
func (h *Handler) ScopesHTTP() http.Handler { return http.HandlerFunc(h.scopes) }

// TreeHTTP is GET /api/v1/knowledge/{scope}/tree.
func (h *Handler) TreeHTTP() http.Handler { return http.HandlerFunc(h.tree) }

// GraphHTTP is GET /api/v1/knowledge/{scope}/graph.
func (h *Handler) GraphHTTP() http.Handler { return http.HandlerFunc(h.graph) }

// ContentHTTP is GET /api/v1/knowledge/{scope}/content.
func (h *Handler) ContentHTTP() http.Handler { return http.HandlerFunc(h.content) }

// SearchHTTP is GET /api/v1/knowledge/{scope}/search.
func (h *Handler) SearchHTTP() http.Handler { return http.HandlerFunc(h.search) }

// ReindexHTTP is POST /api/v1/knowledge/{scope}/reindex.
func (h *Handler) ReindexHTTP() http.Handler { return http.HandlerFunc(h.reindex) }

func (h *Handler) scopes(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, http.StatusUnauthorized, httputil.CodeUnauthenticated, "a bearer token is required")
		return
	}
	infos, err := h.source().Scopes(r.Context())
	if err != nil {
		h.failSource(w, r, "scopes", err)
		return
	}
	out := make([]Scope, 0, len(infos))
	for _, info := range infos {
		if !h.policy().CanRead(caller, info) {
			continue
		}
		out = append(out, h.scopeView(caller, info))
	}
	httputil.WriteJSON(w, http.StatusOK, ScopesResponse{Scopes: out})
}

func (h *Handler) tree(w http.ResponseWriter, r *http.Request) {
	info, ok := h.resolveScope(w, r)
	if !ok {
		return
	}
	page, err := h.source().Tree(r.Context(), info.ID, r.URL.Query().Get("group"), r.URL.Query().Get("cursor"))
	if err != nil {
		h.failSource(w, r, "tree", err)
		return
	}
	nodes := make([]TreeEntry, 0, len(page.Nodes))
	for _, node := range page.Nodes {
		nodes = append(nodes, treeEntry(node))
	}
	httputil.WriteJSON(w, http.StatusOK, TreeResponse{
		Scope: info.ID, Group: r.URL.Query().Get("group"), Nodes: nodes,
		NextCursor: page.NextCursor, Stale: info.Stale,
	})
}

func (h *Handler) graph(w http.ResponseWriter, r *http.Request) {
	info, ok := h.resolveScope(w, r)
	if !ok {
		return
	}
	query := r.URL.Query()
	depth, err := parseDepth(query.Get("depth"))
	if err != nil {
		h.fail(w, http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	kinds, err := parseKinds(query.Get("kinds"))
	if err != nil {
		h.fail(w, http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	data, err := h.source().Graph(r.Context(), info.ID, depth, kinds)
	if err != nil {
		h.failSource(w, r, "graph", err)
		return
	}
	nodes := make([]GraphNode, 0, len(data.Nodes))
	for _, node := range data.Nodes {
		nodes = append(nodes, graphNodeOf(node))
	}
	edges := append([]Edge(nil), data.Edges...)
	httputil.WriteJSON(w, http.StatusOK, GraphResponse{
		Scope: info.ID, Depth: depth, Nodes: nodes, Edges: edges, Stale: info.Stale,
	})
}

func (h *Handler) content(w http.ResponseWriter, r *http.Request) {
	info, ok := h.resolveScope(w, r)
	if !ok {
		return
	}
	path := strings.TrimSpace(r.URL.Query().Get("path"))
	if path == "" {
		h.fail(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "path query parameter is required")
		return
	}
	node, err := h.source().Content(r.Context(), info.ID, path)
	if err != nil {
		h.failSource(w, r, "content", err)
		return
	}
	revision := ""
	if node.ContentRef != nil {
		revision = node.ContentRef.Revision
	}
	httputil.WriteJSON(w, http.StatusOK, ContentResponse{
		Scope: info.ID, Path: node.Path, Node: graphNodeOf(*node),
		Content: node.Content, ContentType: node.ContentType,
		ContentRef: node.ContentRef, Revision: revision,
		UpdatedAt: formatTime(node.UpdatedAt), Stale: info.Stale,
	})
}

func (h *Handler) search(w http.ResponseWriter, r *http.Request) {
	info, ok := h.resolveScope(w, r)
	if !ok {
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		h.fail(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "q query parameter is required")
		return
	}
	if len([]rune(query)) > MaxQueryLen {
		h.fail(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "q is longer than the 256-character cap")
		return
	}
	mode := r.URL.Query().Get("mode")
	if mode == "" {
		mode = "keyword"
	}
	if mode != "keyword" && mode != "hybrid" {
		h.fail(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "mode must be keyword or hybrid")
		return
	}
	result, err := h.source().Search(r.Context(), info.ID, query, mode)
	if err != nil {
		h.failSource(w, r, "search", err)
		return
	}
	hits := make([]SearchHit, 0, len(result.Hits))
	for _, hit := range result.Hits {
		hits = append(hits, SearchHit{
			Node: graphNodeOf(hit.Node), Score: hit.Score, Snippet: hit.Snippet,
		})
	}
	httputil.WriteJSON(w, http.StatusOK, SearchResponse{
		Scope: info.ID, Query: query, Mode: mode, Hits: hits, Total: len(hits),
		Degraded: result.Degraded, Stale: info.Stale,
	})
}

func (h *Handler) reindex(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, http.StatusUnauthorized, httputil.CodeUnauthenticated, "a bearer token is required")
		return
	}
	info, ok := h.lookupScope(w, r)
	if !ok {
		return
	}
	if !h.policy().CanReindex(caller) {
		h.fail(w, http.StatusForbidden, httputil.CodeForbidden,
			"authorization denied: "+string(caller.Role)+" cannot reindex knowledge")
		return
	}
	result, err := h.source().Reindex(r.Context(), info.ID)
	if err != nil {
		h.failSource(w, r, "reindex", err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, ReindexResponse{
		Scope: info.ID, Status: "indexed", Nodes: result.Nodes, Edges: result.Edges,
		Version: result.Version, IndexedAt: formatTime(result.IndexedAt), Changed: result.Changed,
	})
}

// resolveScope authenticates, validates and authorizes {scope} for a read
// route. A caller without access gets 404, never 403: existence must not leak.
func (h *Handler) resolveScope(w http.ResponseWriter, r *http.Request) (ScopeInfo, bool) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, http.StatusUnauthorized, httputil.CodeUnauthenticated, "a bearer token is required")
		return ScopeInfo{}, false
	}
	info, ok := h.lookupScope(w, r)
	if !ok {
		return ScopeInfo{}, false
	}
	if !h.policy().CanRead(caller, info) {
		h.fail(w, http.StatusNotFound, httputil.CodeNotFound, "knowledge scope not found")
		return ScopeInfo{}, false
	}
	return info, true
}

// lookupScope validates the {scope} path token and loads the catalog entry.
func (h *Handler) lookupScope(w http.ResponseWriter, r *http.Request) (ScopeInfo, bool) {
	scopeID := r.PathValue("scope")
	if _, _, ok := ParseScope(scopeID); !ok {
		h.fail(w, http.StatusBadRequest, httputil.CodeInvalidRequest,
			"invalid scope id: expected <kind>:<owner> with kind human|team|agent|project")
		return ScopeInfo{}, false
	}
	info, found, err := h.source().Scope(r.Context(), scopeID)
	if err != nil {
		h.failSource(w, r, "scope", err)
		return ScopeInfo{}, false
	}
	if !found {
		h.fail(w, http.StatusNotFound, httputil.CodeNotFound, "knowledge scope not found")
		return ScopeInfo{}, false
	}
	return info, true
}

// scopeView renders the public scopes[] entry; capabilities are caller-aware.
func (h *Handler) scopeView(caller *identity.Identity, info ScopeInfo) Scope {
	capabilities := []string{"tree", "graph", "content", "search"}
	if h.policy().CanReindex(caller) {
		capabilities = append(capabilities, "reindex")
	}
	return Scope{
		ID: info.ID, Kind: info.Kind, Label: info.Label, Parent: info.Parent,
		Stale: info.Stale, IndexedAt: formatTime(info.IndexedAt), Capabilities: capabilities,
	}
}

// failSource maps Source errors onto the frozen {code,message} envelope.
func (h *Handler) failSource(w http.ResponseWriter, r *http.Request, action string, err error) {
	switch {
	case errors.Is(err, ErrBackendNotWired):
		h.log().Warn("knowledge backend not wired", "action", action, "path", r.URL.Path, "err", err)
		h.fail(w, http.StatusServiceUnavailable, httputil.CodeUpstreamUnavailable,
			"knowledge backend not wired: "+unwrapReason(err))
	case errors.Is(err, ErrScopeNotFound):
		h.fail(w, http.StatusNotFound, httputil.CodeNotFound, "knowledge scope not found")
	case errors.Is(err, ErrNodeNotFound):
		h.fail(w, http.StatusNotFound, httputil.CodeNotFound, "knowledge node not found")
	case errors.Is(err, ErrInvalidCursor):
		h.fail(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid cursor")
	default:
		h.log().Error("knowledge source failed", "action", action, "path", r.URL.Path, "err", err)
		h.fail(w, http.StatusInternalServerError, httputil.CodeInternal, "internal error")
	}
}

func (h *Handler) fail(w http.ResponseWriter, status int, code, message string) {
	httputil.WriteError(w, status, code, message)
}

func (h *Handler) source() Source {
	if h.Source == nil {
		return NewUnwiredSource("knowledge handler has no Source configured")
	}
	return h.Source
}

func (h *Handler) policy() Policy { return h.Policy }

func (h *Handler) log() *slog.Logger {
	if h.Log == nil {
		return slog.Default()
	}
	return h.Log
}

// unwrapReason exposes the operator-facing tail of a wrapped unwired error
// without the sentinel prefix.
func unwrapReason(err error) string {
	msg := err.Error()
	if i := strings.Index(msg, ": "); i >= 0 {
		return msg[i+2:]
	}
	return msg
}

func graphNodeOf(node Node) GraphNode {
	return GraphNode{
		ID: node.ID, Kind: node.Kind, Path: node.Path, Label: node.Label,
		Scope: node.Scope, Virtual: node.Virtual, Resolved: node.Resolved,
		Indexed: node.Indexed, OriginAgent: node.OriginAgent,
	}
}

func treeEntry(node Node) TreeEntry {
	return TreeEntry{
		ID: node.ID, Kind: node.Kind, Path: node.Path, Label: node.Label,
		Scope: node.Scope, Group: node.Group, Virtual: node.Virtual, Resolved: node.Resolved,
		Indexed: node.Indexed, OriginAgent: node.OriginAgent,
		UpdatedAt: formatTime(node.UpdatedAt),
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// parseDepth applies the ?depth= cap: default 2, allowed 1..MaxGraphDepth.
func parseDepth(raw string) (int, error) {
	if raw == "" {
		return DefaultGraphDepth, nil
	}
	depth, err := strconv.Atoi(raw)
	if err != nil || depth < 1 || depth > MaxGraphDepth {
		return 0, errors.New("depth must be an integer between 1 and " + strconv.Itoa(MaxGraphDepth))
	}
	return depth, nil
}

// parseKinds validates the ?kinds= vocabulary (comma separated node kinds).
// Unknown kind tokens are rejected so a client typo cannot silently return a
// misleading graph; the accepted set is the frozen KB node-kind set.
func parseKinds(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	seen := map[string]bool{}
	kinds := make([]string, 0, 4)
	for _, token := range strings.Split(raw, ",") {
		kind := strings.TrimSpace(token)
		if kind == "" {
			continue
		}
		if !nodeKinds[kind] {
			return nil, errors.New("invalid kinds value " + strconv.Quote(kind) + ": unknown node kind")
		}
		if seen[kind] {
			continue
		}
		seen[kind] = true
		kinds = append(kinds, kind)
	}
	return kinds, nil
}
