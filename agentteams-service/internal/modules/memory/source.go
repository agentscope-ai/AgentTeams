package memory

// Source is one immutable content source captured under an anchor's
// PowerContext scope: the contribution primitive of 1412 §5.3 ("POST
// /contributions → PC Source (immutable), with author/source_ref/content
// hash"). Content authority stays in PowerContext; this value is the
// platform's read view of one source record, never a second copy of the
// content. Readers follow fact → source → original message/file along
// the memory_promotions audit row, so the platform never duplicates
// content.
type Source struct {
	ScopeID       string `json:"scope_id"`
	SourceType    string `json:"source_type"`
	SourceID      string `json:"source_id"`
	Content       string `json:"content"`
	Position      int    `json:"position"`
	ContentDigest string `json:"content_digest"`
}

// Contribution is the platform-side payload for one contribution capture.
// ScopeID is the anchor's PowerContext scope; SourceID is stable and
// deterministic (derived from the Idempotency-Key when present, assigned
// by the gateway otherwise) so a replayed capture converges on the one
// PC source with that identity. Metadata carries caller context
// (author, anchor) into the PC source record.
type Contribution struct {
	ScopeID  string
	SourceID string
	Content  string
	Metadata map[string]any
}

// SourceFact is the committed result of one contribution capture.
type SourceFact struct {
	SourceID      string
	ContentDigest string
	Position      int
	// Replayed is true when the capture converged on an already-stored
	// source (stable-identity replay) instead of storing a new one.
	Replayed bool
}
