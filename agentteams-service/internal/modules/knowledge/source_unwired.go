package knowledge

import (
	"context"
	"fmt"
)

// UnwiredSource is the honest "projection backend not wired" source: every
// read and reindex answers ErrBackendNotWired, which the HTTP layer maps to
// 503 upstream_unavailable. It exists so a deployment can state the W4 gap
// explicitly (AGENTTEAMS_SERVICE_KNOWLEDGE_BACKEND=unwired) instead of
// serving an empty graph that looks like "the scope has no knowledge".
//
// The real source to replace it: the W4 indexer fills
// knowledge_nodes/knowledge_edges from PC (human/team/project) and ReMe
// (agent); the Knowledge API then reads that derived store. Neither is part
// of this slice (README "PC 集成缺口").
type UnwiredSource struct {
	// Reason is logged client-side in the 503 message; keep it a short
	// operator-facing phrase, never a credential or DSN.
	Reason string
}

// NewUnwiredSource builds the not-wired source with an optional reason.
func NewUnwiredSource(reason string) *UnwiredSource {
	if reason == "" {
		reason = "PC/ReMe knowledge indexer is not wired yet; the projection store knowledge_nodes/knowledge_edges is empty"
	}
	return &UnwiredSource{Reason: reason}
}

// Name implements Source.
func (u *UnwiredSource) Name() string { return "unwired" }

func (u *UnwiredSource) err() error { return fmt.Errorf("%w: %s", ErrBackendNotWired, u.Reason) }

// Scopes implements Source.
func (u *UnwiredSource) Scopes(context.Context) ([]ScopeInfo, error) { return nil, u.err() }

// Scope implements Source.
func (u *UnwiredSource) Scope(context.Context, string) (ScopeInfo, bool, error) {
	return ScopeInfo{}, false, u.err()
}

// Tree implements Source.
func (u *UnwiredSource) Tree(context.Context, string, string, string) (TreePage, error) {
	return TreePage{}, u.err()
}

// Graph implements Source.
func (u *UnwiredSource) Graph(context.Context, string, int, []string) (GraphData, error) {
	return GraphData{}, u.err()
}

// Content implements Source.
func (u *UnwiredSource) Content(context.Context, string, string) (*Node, error) {
	return nil, u.err()
}

// Search implements Source.
func (u *UnwiredSource) Search(context.Context, string, string, string) (SearchResult, error) {
	return SearchResult{}, u.err()
}

// Reindex implements Source.
func (u *UnwiredSource) Reindex(context.Context, string) (ReindexResult, error) {
	return ReindexResult{}, u.err()
}
