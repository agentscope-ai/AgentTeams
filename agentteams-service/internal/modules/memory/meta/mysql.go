package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
)

// MySQL is the ops-schema implementation of Store. It runs on the service's
// ops pool (unqualified table names against the connection's default schema);
// the migrations/ops 0030..0037 files own the DDL. This package implements CRUD only - no outbox
// publisher, no index builder and no GC run here.
type MySQL struct {
	DB  *sql.DB
	Now func() time.Time
}

// NewMySQL returns a Store over the ops schema pool.
func NewMySQL(db *sql.DB) *MySQL { return &MySQL{DB: db} }

var (
	_ Store    = (*MySQL)(nil)
	_ TxHandle = (*txHandle)(nil)
)

func (s *MySQL) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// dbtx is the subset shared by *sql.DB and *sql.Tx.
type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

const eventColumns = `seq, aggregate_type, aggregate_id, anchor_type, anchor_id, event_type, payload, created_at, published_at, attempts, last_error`

// Tx runs fn in one ops transaction; an error from fn rolls it back.
func (s *MySQL) Tx(ctx context.Context, fn func(h TxHandle) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("memory/meta: begin tx: %w", err)
	}
	h := &txHandle{tx: tx}
	if err := fn(h); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("memory/meta: commit tx: %w", err)
	}
	return nil
}

type txHandle struct{ tx *sql.Tx }

func (h *txHandle) EnqueueEvent(ctx context.Context, e Event) (int64, error) {
	return enqueueEvent(ctx, h.tx, e)
}

func (h *txHandle) UpsertStorageRef(ctx context.Context, r StorageRef) error {
	return upsertStorageRef(ctx, h.tx, r)
}

func (h *txHandle) UpsertKnowledgeNode(ctx context.Context, n KnowledgeNode) error {
	return upsertKnowledgeNode(ctx, h.tx, n)
}

func (h *txHandle) UpsertKnowledgeEdge(ctx context.Context, e KnowledgeEdge) error {
	return upsertKnowledgeEdge(ctx, h.tx, e)
}

func (h *txHandle) RecordPromotion(ctx context.Context, p Promotion) (int64, error) {
	return recordPromotion(ctx, h.tx, p)
}

func (s *MySQL) EnqueueEvent(ctx context.Context, e Event) (int64, error) {
	return enqueueEvent(ctx, s.DB, e)
}

func enqueueEvent(ctx context.Context, db dbtx, e Event) (int64, error) {
	if !e.Anchor.Valid() {
		return 0, memory.ErrInvalidAnchor
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	res, err := db.ExecContext(ctx, `INSERT INTO memory_outbox
  (aggregate_type, aggregate_id, anchor_type, anchor_id, event_type, payload, created_at)
  VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.AggregateType, e.AggregateID, string(e.Anchor.Kind), e.Anchor.ID,
		e.EventType, e.Payload, e.CreatedAt)
	if err != nil {
		return 0, fmt.Errorf("memory/meta: enqueue event: %w", err)
	}
	return res.LastInsertId()
}

// PendingEvents returns the unpublished events in seq order.
func (s *MySQL) PendingEvents(ctx context.Context, limit int) ([]Event, error) {
	q := `SELECT ` + eventColumns + ` FROM memory_outbox WHERE published_at IS NULL ORDER BY seq`
	var (
		rows *sql.Rows
		err  error
	)
	if limit > 0 {
		rows, err = s.DB.QueryContext(ctx, q+" LIMIT ?", limit)
	} else {
		rows, err = s.DB.QueryContext(ctx, q)
	}
	if err != nil {
		return nil, fmt.Errorf("memory/meta: pending events: %w", err)
	}
	defer rows.Close()
	return scanEvents(rows)
}

// EventsSince returns events with seq > since in ascending seq order, up to
// limit rows (limit 0 = no limit). allowed==nil returns events for every
// anchor; a non-nil allowed restricts the result to those anchors (an empty
// list yields no rows).
func (s *MySQL) EventsSince(ctx context.Context, since int64, limit int, allowed []memory.Anchor) ([]Event, error) {
	if allowed != nil && len(allowed) == 0 {
		return nil, nil
	}
	q := `SELECT ` + eventColumns + ` FROM memory_outbox WHERE seq > ?`
	args := []any{since}
	if len(allowed) > 0 {
		q += ` AND (`
		for i, a := range allowed {
			if i > 0 {
				q += ` OR `
			}
			q += `(anchor_type = ? AND anchor_id = ?)`
			args = append(args, string(a.Kind), a.ID)
		}
		q += `)`
	}
	q += ` ORDER BY seq ASC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("memory/meta: events since: %w", err)
	}
	defer rows.Close()
	return scanEvents(rows)
}

// MaxSeq returns the highest outbox seq (0 when the outbox is empty).
func (s *MySQL) MaxSeq(ctx context.Context) (int64, error) {
	var n int64
	err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM memory_outbox`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("memory/meta: max seq: %w", err)
	}
	return n, nil
}

// MarkPublished stamps published_at on a still-pending row only.
func (s *MySQL) MarkPublished(ctx context.Context, seq int64, at time.Time) error {
	if at.IsZero() {
		at = s.now()
	}
	_, err := s.DB.ExecContext(ctx,
		`UPDATE memory_outbox SET published_at = ? WHERE seq = ? AND published_at IS NULL`,
		at.UTC(), seq)
	if err != nil {
		return fmt.Errorf("memory/meta: mark published: %w", err)
	}
	return nil
}

// RecordDeliveryFailure records one failed delivery on a still-pending row.
func (s *MySQL) RecordDeliveryFailure(ctx context.Context, seq int64, lastError string) error {
	_, err := s.DB.ExecContext(ctx,
		`UPDATE memory_outbox SET attempts = attempts + 1, last_error = ? WHERE seq = ? AND published_at IS NULL`,
		lastError, seq)
	if err != nil {
		return fmt.Errorf("memory/meta: record delivery failure: %w", err)
	}
	return nil
}

// scanEvents drains an eventColumns row set into Event values.
func scanEvents(rows *sql.Rows) ([]Event, error) {
	var out []Event
	for rows.Next() {
		var (
			e         Event
			anchorTyp string
			anchorID  string
			published sql.NullTime
			lastErr   sql.NullString
		)
		if err := rows.Scan(&e.Seq, &e.AggregateType, &e.AggregateID, &anchorTyp, &anchorID,
			&e.EventType, &e.Payload, &e.CreatedAt, &published, &e.Attempts, &lastErr); err != nil {
			return nil, fmt.Errorf("memory/meta: scan event: %w", err)
		}
		e.LastError = lastErr.String
		e.Anchor = memory.Anchor{Kind: memory.Kind(anchorTyp), ID: anchorID}
		if published.Valid {
			t := published.Time
			e.PublishedAt = &t
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *MySQL) UpsertStorageRef(ctx context.Context, r StorageRef) error {
	return upsertStorageRef(ctx, s.DB, r)
}

func upsertStorageRef(ctx context.Context, db dbtx, r StorageRef) error {
	if r.ObjectKey == "" || r.OwnerType == "" || r.OwnerID == "" {
		return fmt.Errorf("memory/meta: storage ref needs object_key, owner_type and owner_id")
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	_, err := db.ExecContext(ctx, `INSERT INTO storage_refs
  (object_key, sha256, size_bytes, owner_type, owner_id, created_at)
  VALUES (?, ?, ?, ?, ?, ?)
  ON DUPLICATE KEY UPDATE sha256=VALUES(sha256), size_bytes=VALUES(size_bytes)`,
		r.ObjectKey, r.SHA256, r.SizeBytes, r.OwnerType, r.OwnerID, r.CreatedAt)
	if err != nil {
		return fmt.Errorf("memory/meta: upsert storage ref: %w", err)
	}
	return nil
}

func (s *MySQL) GetStorageRef(ctx context.Context, objectKey, ownerType, ownerID string) (StorageRef, error) {
	var r StorageRef
	err := s.DB.QueryRowContext(ctx, `SELECT object_key, sha256, size_bytes, owner_type, owner_id, created_at
  FROM storage_refs WHERE object_key=? AND owner_type=? AND owner_id=?`,
		objectKey, ownerType, ownerID).
		Scan(&r.ObjectKey, &r.SHA256, &r.SizeBytes, &r.OwnerType, &r.OwnerID, &r.CreatedAt)
	if err != nil {
		return StorageRef{}, err
	}
	return r, nil
}

func (s *MySQL) DeleteStorageRef(ctx context.Context, objectKey, ownerType, ownerID string) error {
	_, err := s.DB.ExecContext(ctx,
		`DELETE FROM storage_refs WHERE object_key=? AND owner_type=? AND owner_id=?`,
		objectKey, ownerType, ownerID)
	if err != nil {
		return fmt.Errorf("memory/meta: delete storage ref: %w", err)
	}
	return nil
}

func (s *MySQL) UpsertKnowledgeNode(ctx context.Context, n KnowledgeNode) error {
	return upsertKnowledgeNode(ctx, s.DB, n)
}

func upsertKnowledgeNode(ctx context.Context, db dbtx, n KnowledgeNode) error {
	if !n.Anchor.Valid() || n.NodeID == "" {
		return fmt.Errorf("memory/meta: knowledge node needs a valid anchor and node id")
	}
	if n.UpdatedAt.IsZero() {
		n.UpdatedAt = time.Now().UTC()
	}
	_, err := db.ExecContext(ctx, `INSERT INTO knowledge_nodes
  (anchor_type, anchor_id, node_id, kind, path, title, version, meta, updated_at)
  VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, 0), NULLIF(?, ''), ?)
  ON DUPLICATE KEY UPDATE kind=VALUES(kind), path=VALUES(path), title=VALUES(title),
   version=VALUES(version), meta=VALUES(meta), updated_at=VALUES(updated_at)`,
		string(n.Anchor.Kind), n.Anchor.ID, n.NodeID, n.Kind, n.Path, n.Title,
		n.Version, n.Meta, n.UpdatedAt)
	if err != nil {
		return fmt.Errorf("memory/meta: upsert knowledge node: %w", err)
	}
	return nil
}

func (s *MySQL) UpsertKnowledgeEdge(ctx context.Context, e KnowledgeEdge) error {
	return upsertKnowledgeEdge(ctx, s.DB, e)
}

func upsertKnowledgeEdge(ctx context.Context, db dbtx, e KnowledgeEdge) error {
	if !e.Anchor.Valid() || e.SrcID == "" || e.DstID == "" || e.Kind == "" {
		return fmt.Errorf("memory/meta: knowledge edge needs a valid anchor, endpoints and kind")
	}
	_, err := db.ExecContext(ctx, `INSERT INTO knowledge_edges
  (anchor_type, anchor_id, src_id, dst_id, kind) VALUES (?, ?, ?, ?, ?)
  ON DUPLICATE KEY UPDATE kind=VALUES(kind)`,
		string(e.Anchor.Kind), e.Anchor.ID, e.SrcID, e.DstID, e.Kind)
	if err != nil {
		return fmt.Errorf("memory/meta: upsert knowledge edge: %w", err)
	}
	return nil
}

// ListKnowledgeNodes returns one anchor's derived nodes, ordered by node id
// (stable across rebuilds, so a graph response can be rendered deterministically).
func (s *MySQL) ListKnowledgeNodes(ctx context.Context, anchor memory.Anchor) ([]KnowledgeNode, error) {
	if !anchor.Valid() {
		return nil, memory.ErrInvalidAnchor
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT node_id, kind, path, title, version, meta, updated_at
  FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=? ORDER BY node_id`,
		string(anchor.Kind), anchor.ID)
	if err != nil {
		return nil, fmt.Errorf("memory/meta: list knowledge nodes: %w", err)
	}
	defer rows.Close()
	var out []KnowledgeNode
	for rows.Next() {
		n := KnowledgeNode{Anchor: anchor}
		var (
			title sql.NullString
			ver   sql.NullInt64
			meta  sql.NullString
		)
		if err := rows.Scan(&n.NodeID, &n.Kind, &n.Path, &title, &ver, &meta, &n.UpdatedAt); err != nil {
			return nil, fmt.Errorf("memory/meta: scan knowledge node: %w", err)
		}
		n.Title, n.Version, n.Meta = title.String, ver.Int64, meta.String
		out = append(out, n)
	}
	return out, rows.Err()
}

// ListKnowledgeEdges returns one anchor's derived edges, ordered by
// (src, dst, kind).
func (s *MySQL) ListKnowledgeEdges(ctx context.Context, anchor memory.Anchor) ([]KnowledgeEdge, error) {
	if !anchor.Valid() {
		return nil, memory.ErrInvalidAnchor
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT src_id, dst_id, kind
  FROM knowledge_edges WHERE anchor_type=? AND anchor_id=? ORDER BY src_id, dst_id, kind`,
		string(anchor.Kind), anchor.ID)
	if err != nil {
		return nil, fmt.Errorf("memory/meta: list knowledge edges: %w", err)
	}
	defer rows.Close()
	var out []KnowledgeEdge
	for rows.Next() {
		e := KnowledgeEdge{Anchor: anchor}
		if err := rows.Scan(&e.SrcID, &e.DstID, &e.Kind); err != nil {
			return nil, fmt.Errorf("memory/meta: scan knowledge edge: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// LookupIdempotency returns the memory_idempotency record stored under
// scopedKey (memory.NewEntry.ScopedKey form).
func (s *MySQL) LookupIdempotency(ctx context.Context, scopedKey string) (IdempotencyRecord, bool, error) {
	if scopedKey == "" {
		return IdempotencyRecord{}, false, nil
	}
	var rec IdempotencyRecord
	err := s.DB.QueryRowContext(ctx,
		`SELECT entry_id, payload_hash FROM memory_idempotency WHERE idem_key = ?`, scopedKey).
		Scan(&rec.EntryID, &rec.PayloadHash)
	if errors.Is(err, sql.ErrNoRows) {
		return IdempotencyRecord{}, false, nil
	}
	if err != nil {
		return IdempotencyRecord{}, false, fmt.Errorf("memory/meta: lookup idempotency: %w", err)
	}
	return rec, true, nil
}

// RecordIdempotency stores the first-created entry record for scopedKey.
// An identical existing row is a no-op; any other existing row (the
// concurrent-create race) returns ErrIdempotencyExists.
func (s *MySQL) RecordIdempotency(ctx context.Context, scopedKey string, anchor memory.Anchor, entryID, payloadHash string) error {
	if scopedKey == "" || !anchor.Valid() || entryID == "" || payloadHash == "" {
		return fmt.Errorf("memory/meta: record idempotency needs a scoped key, valid anchor, entry id and payload hash")
	}
	var exHash, exEntry string
	err := s.DB.QueryRowContext(ctx,
		`SELECT payload_hash, entry_id FROM memory_idempotency WHERE idem_key = ?`, scopedKey).
		Scan(&exHash, &exEntry)
	switch {
	case err == nil:
		if exHash == payloadHash && exEntry == entryID {
			return nil
		}
		return ErrIdempotencyExists
	case errors.Is(err, sql.ErrNoRows):
	default:
		return fmt.Errorf("memory/meta: lookup idempotency: %w", err)
	}
	_, err = s.DB.ExecContext(ctx,
		`INSERT INTO memory_idempotency (idem_key, anchor_type, anchor_id, entry_id, payload_hash, created_at)
   VALUES (?, ?, ?, ?, ?, ?)`,
		scopedKey, string(anchor.Kind), anchor.ID, entryID, payloadHash, s.now())
	if err != nil {
		if isMySQLDuplicateKey(err) {
			// Backstop for the pre-check race: another writer inserted
			// between the SELECT and the INSERT; the engine surfaced 1062.
			return ErrIdempotencyExists
		}
		return fmt.Errorf("memory/meta: record idempotency: %w", err)
	}
	return nil
}

// DeleteIdempotency removes the record(s) pointing at (anchor, entryID)
// so a forgotten entry's key is unknown again (Store contract).
func (s *MySQL) DeleteIdempotency(ctx context.Context, anchor memory.Anchor, entryID string) error {
	if !anchor.Valid() || entryID == "" {
		return fmt.Errorf("memory/meta: delete idempotency needs a valid anchor and entry id")
	}
	_, err := s.DB.ExecContext(ctx,
		`DELETE FROM memory_idempotency WHERE anchor_type = ? AND anchor_id = ? AND entry_id = ?`,
		string(anchor.Kind), anchor.ID, entryID)
	if err != nil {
		return fmt.Errorf("memory/meta: delete idempotency: %w", err)
	}
	return nil
}

const promotionColumns = `id, anchor_type, anchor_id, source_ref, entry_ref, actor, rationale, created_at`

// RecordPromotion appends one memory_promotions row (0002): the explicit
// promotion act, written only on promote, never by ordinary writes.
func (s *MySQL) RecordPromotion(ctx context.Context, p Promotion) (int64, error) {
	return recordPromotion(ctx, s.DB, p)
}

func recordPromotion(ctx context.Context, db dbtx, p Promotion) (int64, error) {
	if !p.Anchor.Valid() {
		return 0, memory.ErrInvalidAnchor
	}
	if p.SourceRef == "" {
		return 0, errors.New("memory/meta: promotion needs a source_ref")
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now().UTC()
	}
	res, err := db.ExecContext(ctx, `INSERT INTO memory_promotions
  (anchor_type, anchor_id, source_ref, entry_ref, actor, rationale, created_at)
  VALUES (?, ?, ?, ?, ?, ?, ?)`,
		string(p.Anchor.Kind), p.Anchor.ID, p.SourceRef, p.EntryRef, p.Actor, p.Rationale, p.CreatedAt)
	if err != nil {
		return 0, fmt.Errorf("memory/meta: record promotion: %w", err)
	}
	return res.LastInsertId()
}

// PromotionBySource returns the newest promotion recorded for
// (anchor, sourceRef); ok is false when no row exists.
func (s *MySQL) PromotionBySource(ctx context.Context, a memory.Anchor, sourceRef string) (Promotion, bool, error) {
	if !a.Valid() || sourceRef == "" {
		return Promotion{}, false, errors.New("memory/meta: promotion lookup needs a valid anchor and source ref")
	}
	p, err := scanPromotion(s.DB.QueryRowContext(ctx, `SELECT `+promotionColumns+`
  FROM memory_promotions WHERE anchor_type = ? AND anchor_id = ? AND source_ref = ?
  ORDER BY id DESC LIMIT 1`, string(a.Kind), a.ID, sourceRef))
	if errors.Is(err, sql.ErrNoRows) {
		return Promotion{}, false, nil
	}
	if err != nil {
		return Promotion{}, false, err
	}
	return p, true, nil
}

// ListPromotions returns the anchor's promotion rows newest first.
func (s *MySQL) ListPromotions(ctx context.Context, a memory.Anchor, limit int) ([]Promotion, error) {
	if !a.Valid() {
		return nil, memory.ErrInvalidAnchor
	}
	q := `SELECT ` + promotionColumns + ` FROM memory_promotions
  WHERE anchor_type = ? AND anchor_id = ? ORDER BY id DESC`
	args := []any{string(a.Kind), a.ID}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("memory/meta: list promotions: %w", err)
	}
	defer rows.Close()
	var out []Promotion
	for rows.Next() {
		p, err := scanPromotion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// promotionScanner is the scan surface shared by *sql.Row and *sql.Rows.
type promotionScanner interface {
	Scan(dest ...any) error
}

func scanPromotion(row promotionScanner) (Promotion, error) {
	var (
		p          Promotion
		anchorType string
	)
	if err := row.Scan(&p.ID, &anchorType, &p.Anchor.ID, &p.SourceRef, &p.EntryRef,
		&p.Actor, &p.Rationale, &p.CreatedAt); err != nil {
		return Promotion{}, fmt.Errorf("memory/meta: scan promotion: %w", err)
	}
	p.Anchor = memory.Anchor{Kind: memory.Kind(anchorType), ID: p.Anchor.ID}
	return p, nil
}

// isMySQLDuplicateKey reports MySQL error 1062 (duplicate entry).
func isMySQLDuplicateKey(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}
