// Package anchors maps the four AgentTeams anchors to PowerContext scopes.
// The mapping is data, not authorization: callers still resolve ACL first.
//
// Every successful Store.Upsert emits one memory.anchor.upserted outbox
// event (design 1412-02 §4.4 event list) in the same transaction as the
// pc_anchors write: the registry row and the event row are one domain
// fact, and the outbox replay contract requires events to land in the same
// transaction as the business write. The payload carries ids and the
// backend kind only — never full text, never credentials. v1 semantics:
// one event per successful Upsert call, including an idempotent re-upsert
// that only refreshes updated_at; the caller controls call frequency
// (both current call paths invoke Upsert only when registration work is
// actually required).
package anchors

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

type Type string

// Valid reports whether t is one of the four AgentTeams anchor types.
func (t Type) Valid() bool {
	switch t {
	case Human, Team, Agent, Project:
		return true
	}
	return false
}

const (
	Human   Type = "human"
	Team    Type = "team"
	Agent   Type = "agent"
	Project Type = "project"
)

type Anchor struct {
	Type         Type      `json:"anchor_type"`
	ID           string    `json:"anchor_id"`
	PCScopeID    string    `json:"pc_scope_id"`
	BackendKind  string    `json:"backend_kind"`
	Capabilities string    `json:"capabilities_json,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (a Anchor) Validate() error {
	if !a.Type.Valid() {
		return fmt.Errorf("invalid anchor_type %q", a.Type)
	}
	if strings.TrimSpace(a.ID) == "" || len(a.ID) > 191 {
		return errors.New("anchor_id is required and at most 191 chars")
	}
	if strings.TrimSpace(a.PCScopeID) == "" || len(a.PCScopeID) > 191 {
		return errors.New("pc_scope_id is required and at most 191 chars")
	}
	if a.BackendKind == "" {
		a.BackendKind = "powercontext"
	}
	if a.BackendKind != "powercontext" {
		return fmt.Errorf("unsupported backend_kind %q", a.BackendKind)
	}
	return nil
}

// EventAnchorUpserted is the design §4.4 event emitted whenever an anchor
// row is upserted (new registration or field update).
const EventAnchorUpserted = "memory.anchor.upserted"

// anchorUpsertedEventPayload is the compact change fact of a
// memory.anchor.upserted event: ids and backend kind only — never full
// text, never credentials (design §4.4 payload rule). The field order is
// pinned by the struct marshaling (a map would sort keys and drift between
// writers), matching the promotion/export payload shapes.
type anchorUpsertedEventPayloadShape struct {
	EventType   string    `json:"event_type"`
	AnchorType  string    `json:"anchor_type"`
	AnchorID    string    `json:"anchor_id"`
	PCScopeID   string    `json:"pc_scope_id"`
	BackendKind string    `json:"backend_kind"`
	Timestamp   time.Time `json:"timestamp"`
}

func anchorUpsertedEventPayload(a Anchor, at time.Time) string {
	b, err := json.Marshal(anchorUpsertedEventPayloadShape{
		EventType:   EventAnchorUpserted,
		AnchorType:  string(a.Type),
		AnchorID:    a.ID,
		PCScopeID:   a.PCScopeID,
		BackendKind: a.BackendKind,
		Timestamp:   at,
	})
	if err != nil {
		return "{}"
	}
	return string(b)
}

// ErrScopeTaken is returned when pc_scope_id is already anchored to a
// different (anchor_type, anchor_id) pair (uk_pc_anchors_scope; MySQL 1062).
var ErrScopeTaken = errors.New("pc_scope_id is already anchored to another anchor")

type Store struct {
	DB  *sql.DB
	Now func() time.Time
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *Store) Upsert(ctx context.Context, a Anchor) (Anchor, error) {
	if err := a.Validate(); err != nil {
		return Anchor{}, err
	}
	if a.BackendKind == "" {
		a.BackendKind = "powercontext"
	}
	now := s.now()

	// The registry row and its memory.anchor.upserted outbox event (design
	// 1412-02 §4.4) are one domain fact, so they commit in one transaction:
	// a crash between the two would otherwise leave a registered anchor
	// with no event (or an event with no row).
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Anchor{}, fmt.Errorf("anchors: begin upsert tx: %w", err)
	}
	defer tx.Rollback()

	// A pc_scope_id belongs to exactly one anchor (uk_pc_anchors_scope).
	// Check ownership first: ON DUPLICATE KEY UPDATE would otherwise treat a
	// scope owned by another anchor as a plain duplicate and silently update the
	// other anchor's row instead of failing.
	var ownerType, ownerID string
	err = tx.QueryRowContext(ctx,
		"SELECT anchor_type, anchor_id FROM pc_anchors WHERE pc_scope_id=?", a.PCScopeID).
		Scan(&ownerType, &ownerID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Anchor{}, err
	}
	if err == nil && (ownerType != string(a.Type) || ownerID != a.ID) {
		return Anchor{}, ErrScopeTaken
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO pc_anchors (anchor_type, anchor_id, pc_scope_id, backend_kind, capabilities_json, created_at, updated_at)
VALUES (?, ?, ?, ?, NULLIF(?, ''), ?, ?)
ON DUPLICATE KEY UPDATE pc_scope_id=VALUES(pc_scope_id), backend_kind=VALUES(backend_kind),
 capabilities_json=VALUES(capabilities_json), updated_at=VALUES(updated_at)`,
		string(a.Type), a.ID, a.PCScopeID, a.BackendKind, a.Capabilities, now, now)
	if err != nil {
		if isDuplicateKey(err) {
			// Backstop for the pre-check race (another writer won between the
			// SELECT and the INSERT and the engine surfaced 1062).
			return Anchor{}, ErrScopeTaken
		}
		return Anchor{}, err
	}
	// The event lands in the same transaction: same fact, same commit.
	if _, err := tx.ExecContext(ctx, `
INSERT INTO memory_outbox
  (aggregate_type, aggregate_id, anchor_type, anchor_id, event_type, payload, created_at)
  VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"anchor", string(a.Type)+":"+a.ID, string(a.Type), a.ID,
		EventAnchorUpserted, anchorUpsertedEventPayload(a, now), now); err != nil {
		return Anchor{}, fmt.Errorf("anchors: enqueue %s: %w", EventAnchorUpserted, err)
	}
	if err := tx.Commit(); err != nil {
		return Anchor{}, fmt.Errorf("anchors: commit upsert tx: %w", err)
	}
	return s.Get(ctx, a.Type, a.ID)
}

// isDuplicateKey reports MySQL error 1062 (duplicate entry).
func isDuplicateKey(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}

func (s *Store) Get(ctx context.Context, t Type, id string) (Anchor, error) {
	var a Anchor
	var caps sql.NullString
	err := s.DB.QueryRowContext(ctx, `
SELECT anchor_type, anchor_id, pc_scope_id, backend_kind, capabilities_json, created_at, updated_at
FROM pc_anchors WHERE anchor_type=? AND anchor_id=?`, string(t), id).
		Scan(&a.Type, &a.ID, &a.PCScopeID, &a.BackendKind, &caps, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return Anchor{}, err
	}
	a.Capabilities = caps.String
	return a, nil
}

// List returns every registered anchor ordered by (type, id). It backs the
// L1 inventory read path of the memory gateway; the rows are the single
// pc_anchors registry, not a second source.
func (s *Store) List(ctx context.Context) ([]Anchor, error) {
	rows, err := s.DB.QueryContext(ctx, `
SELECT anchor_type, anchor_id, pc_scope_id, backend_kind, capabilities_json, created_at, updated_at
FROM pc_anchors ORDER BY anchor_type, anchor_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Anchor
	for rows.Next() {
		var a Anchor
		var caps sql.NullString
		if err := rows.Scan(&a.Type, &a.ID, &a.PCScopeID, &a.BackendKind, &caps, &a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		a.Capabilities = caps.String
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) ScopeFor(ctx context.Context, t Type, id string) (string, error) {
	var scope string
	err := s.DB.QueryRowContext(ctx, "SELECT pc_scope_id FROM pc_anchors WHERE anchor_type=? AND anchor_id=?", string(t), id).Scan(&scope)
	return scope, err
}

func (s *Store) ScopeForString(ctx context.Context, anchorType, anchorID string) (string, error) {
	return s.ScopeFor(ctx, Type(anchorType), anchorID)
}

func (s *Store) Exists(ctx context.Context, scopeID string) (bool, error) {
	var one int
	err := s.DB.QueryRowContext(ctx, "SELECT 1 FROM pc_anchors WHERE pc_scope_id=?", scopeID).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) ByScope(ctx context.Context, scopeID string) (Anchor, error) {
	var a Anchor
	var caps sql.NullString
	err := s.DB.QueryRowContext(ctx, `
SELECT anchor_type, anchor_id, pc_scope_id, backend_kind, capabilities_json, created_at, updated_at
FROM pc_anchors WHERE pc_scope_id=?`, scopeID).
		Scan(&a.Type, &a.ID, &a.PCScopeID, &a.BackendKind, &caps, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return Anchor{}, err
	}
	a.Capabilities = caps.String
	return a, nil
}
