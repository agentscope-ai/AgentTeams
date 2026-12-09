// Package memory is the memory domain contract of agentteams-service: the
// four-kind anchor vocabulary, entries, the revision/CAS Store interface,
// domain errors and idempotency.
//
// Placement: memory is a service domain (the PowerContext content authority
// is a service module). This package owns no server routes and no boot
// wiring — it is the W0 contract skeleton. Content backends are the
// PowerContext adapters in internal/modules/memory/pc (W1 maps them onto the
// powercontext module proxy); the HTTP semantics in
// internal/modules/memory/memoryapi are mounted by the W1 memory gateway once
// authn/authz exist. The platform (meta) tables this domain owns live in the
// service `mem` schema and are applied by the service migration runner
// (migrations/mem), never by a package-local migration line.
//
// The anchor registry stays in internal/modules/anchors (table pc_anchors):
// memory never keeps a second registry. Anchor.Kind aliases anchors.Type so
// the four-kind vocabulary has one source of truth.
package memory

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/anchors"
)

// Kind is a memory anchor kind: exactly the four AgentTeams anchors.
// There is no global memory scope, and "shared" collaboration material is
// not a kind. It aliases anchors.Type (modules/anchors owns the anchor
// vocabulary and the pc_anchors registry).
type Kind = anchors.Type

const (
	KindHuman   = anchors.Human
	KindTeam    = anchors.Team
	KindAgent   = anchors.Agent
	KindProject = anchors.Project
)

// Anchor is the stable key of a memory scope: kind plus stable id.
//
// Anchors are keyed by stable identity (human id, team id, agent id,
// project id), never by display name or instance name: renaming never moves
// memory. Name-to-id resolution happens in the W1 gateway before an anchor
// is used, and the same (kind, id) pair keys the pc_anchors row.
type Anchor struct {
	Kind Kind
	ID   string
}

// ErrInvalidAnchor is returned by ParseAnchor for malformed anchors
// (unknown kind, missing id, wrong shape). The message is static: it
// never echoes the input.
var ErrInvalidAnchor = errors.New("memory: invalid anchor: expected <kind>:<id> with kind one of human, team, agent, project")

// ParseAnchor parses "human:alice" into an Anchor. The kind must be one
// of the four known kinds (lowercase). The id must be non-empty and is
// taken verbatim after the first colon (it may itself contain ':', e.g.
// a Matrix user id).
func ParseAnchor(s string) (Anchor, error) {
	kind, id, ok := strings.Cut(s, ":")
	if !ok || id == "" || !Kind(kind).Valid() {
		return Anchor{}, ErrInvalidAnchor
	}
	return Anchor{Kind: Kind(kind), ID: id}, nil
}

// Valid reports whether the anchor has a known kind and a non-empty id.
func (a Anchor) Valid() bool { return a.ID != "" && a.Kind.Valid() }

// String renders the canonical "kind:id" form.
func (a Anchor) String() string { return string(a.Kind) + ":" + a.ID }

// MarshalJSON renders an anchor as its canonical string form.
func (a Anchor) MarshalJSON() ([]byte, error) {
	if !a.Valid() {
		return nil, ErrInvalidAnchor
	}
	return json.Marshal(a.String())
}

// UnmarshalJSON parses the canonical "kind:id" string form.
func (a *Anchor) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return ErrInvalidAnchor
	}
	anchor, err := ParseAnchor(s)
	if err != nil {
		return ErrInvalidAnchor
	}
	*a = anchor
	return nil
}
