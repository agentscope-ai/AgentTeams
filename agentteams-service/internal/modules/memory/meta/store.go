// Package meta is the MemoryMetaStore contract for the platform memory meta
// database in the service `ops` schema (D127): the outbox, the object-store refs and
// the derived knowledge tables.
//
// Placement: the service owns these platform tables in ops and the single
// forward-only migration runner (internal/kernel/db, files under migrations/ops). This
// package therefore has no migration runner and no EnsureSchema: the runner
// applies 0030-0037 at boot, and the schema drift gate (schema_test.go) pins
// the store SQL to that DDL.
//
// The anchor registry is NOT duplicated here: anchors live in
// internal/modules/anchors (pc_anchors), and every row in this package keys
// its anchor by the same (anchor_type, anchor_id) pair.
//
// Current scope: contract plus a MySQL implementation with CRUD only (no
// outbox publisher, no index builder, no GC). The gateway writes an event in
// the same transaction as the business write through Store.Tx.
package meta

import (
	"context"
	"errors"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
)

// Event is one memory_outbox row: a domain fact that outlives the write that
// produced it. Payload carries ids, versions and summaries only - never full
// text, never credentials.
type Event struct {
	Seq           int64
	AggregateType string // entry | anchor | promotion | export
	AggregateID   string
	Anchor        memory.Anchor
	EventType     string // memory.entry.created | updated | deleted | promoted | ...
	Payload       string // JSON
	CreatedAt     time.Time
	PublishedAt   *time.Time // nil = pending
	Attempts      int
	LastError     string
}

// StorageRef is one storage_refs row: the single reference source for
// object-store GC. A blob is deleted only at refcount 0 (no GC yet).
type StorageRef struct {
	ObjectKey string
	SHA256    string
	SizeBytes int64
	OwnerType string // memory | knowledge | export | backup
	OwnerID   string
	CreatedAt time.Time
}

// KnowledgeNode is one knowledge_nodes row: a derived index entry, never the
// source of truth (drop/rebuild allowed; the knowledge indexer rebuilds it).
type KnowledgeNode struct {
	Anchor    memory.Anchor
	NodeID    string
	Kind      string // document|profile|memory|source|digest|daily|handoff|experience|skill
	Path      string
	Title     string
	Version   int64  // 0 = none
	Meta      string // JSON, "" = none
	UpdatedAt time.Time
}

// KnowledgeEdge is one knowledge_edges row. Both endpoints belong to the same
// anchor (scope-local graph); the anchor is part of the primary key.
type KnowledgeEdge struct {
	Anchor memory.Anchor
	SrcID  string
	DstID  string
	Kind   string // wikilink|source|promotion|reference
}

// TxHandle is one open meta transaction: the write surface Store.Tx handlers
// get. The rule "every mutation appends its outbox event in the same
// transaction" is expressible exactly through this handle.
type TxHandle interface {
	EnqueueEvent(ctx context.Context, e Event) (int64, error)
	UpsertStorageRef(ctx context.Context, r StorageRef) error
	UpsertKnowledgeNode(ctx context.Context, n KnowledgeNode) error
	UpsertKnowledgeEdge(ctx context.Context, e KnowledgeEdge) error
	RecordPromotion(ctx context.Context, p Promotion) (int64, error)
	// CompleteExportJob finishes one export job in this transaction: the
	// job row moves running -> done with its object key + sha256, one
	// memory_exports row is appended, the blob's storage_refs row is
	// upserted (owner_type=export, owner_id=job id) and the
	// memory.export.done outbox event is enqueued. Everything commits or
	// rolls back together (design 1412-02 L231). The update affects one
	// row only when the job is still running; a job that already left
	// the running state loses the race and the transaction returns
	// ErrExportJobState so the caller can abort.
	CompleteExportJob(ctx context.Context, jobID int64, objectKey, sha256 string, sizeBytes int64, a memory.Anchor, format string, at time.Time) error
	// FailExportJob marks one job failed (from any non-terminal state)
	// with its error text and enqueues the memory.export.failed event in
	// this transaction. The job row is the failure record; the event is
	// the delivery fact (design §4.4 event list).
	FailExportJob(ctx context.Context, jobID int64, errMsg string, a memory.Anchor, at time.Time) error
}

// IdempotencyRecord is one memory_idempotency row: the first entry created
// under an (anchor, Idempotency-Key) pair. PayloadHash fingerprints
// anchor + content_type + text (memory.PayloadHash). A replay with the
// same payload returns the first entry; a different payload is an
// idempotency conflict, never a second create.
type IdempotencyRecord struct {
	EntryID     string
	PayloadHash string
}

// ErrIdempotencyExists is returned by RecordIdempotency when the scoped
// key already has a row (the concurrent-create race loser); the stored
// row is the winner's and is left untouched.
var ErrIdempotencyExists = errors.New("memory/meta: idempotency record already exists")

// Promotion is one memory_promotions row (0002-memory-promotions.sql):
// an explicit promotion act — a source captured under an anchor was
// promoted into that anchor's team fact. The row is written ONLY on
// promote, never by ordinary writes (1412 §5.2 step 5), and is the audit
// record linking fact → source → original message/file.
// The struct is also marshaled into API bodies (the 409 promotion-conflict
// response names the existing row), so field tags render the snake_case API
// shape everywhere.
type Promotion struct {
	ID        int64         `json:"id"`
	Anchor    memory.Anchor `json:"anchor"`
	SourceRef string        `json:"source_ref"`
	// EntryRef is the team-fact entry the promotion created under the
	// anchor (empty only for rows written before the fact entry existed).
	EntryRef  string    `json:"entry_ref"`
	Actor     string    `json:"actor"`
	Rationale string    `json:"rationale"`
	CreatedAt time.Time `json:"created_at"`
}

// Export is one memory_exports row (0003-memory-exports.sql): a completed
// export — the blob lives in the object store, this row is the audit
// record (anchor + format + object key + content hash). It is also
// marshaled into API bodies, so field tags render the snake_case API
// shape.
type Export struct {
	ID        int64         `json:"id"`
	Anchor    memory.Anchor `json:"anchor"`
	Format    string        `json:"format"`
	ObjectKey string        `json:"object_key"`
	SHA256    string        `json:"sha256"`
	CreatedAt time.Time     `json:"created_at"`
}

// ExportJob is one memory_export_jobs row (0008-memory-export-jobs.sql):
// the async export state machine pending -> running -> done|failed. The
// blob goes to the object store, never into the database (design L158);
// when done, ObjectKey + SHA256 point at it.
type ExportJob struct {
	ID        int64         `json:"id"`
	Anchor    memory.Anchor `json:"anchor"`
	Format    string        `json:"format"`
	Status    string        `json:"status"` // pending|running|done|failed
	ObjectKey string        `json:"object_key"`
	SHA256    string        `json:"sha256"`
	Error     string        `json:"error"`
	CreatedAt time.Time     `json:"created_at"`
	UpdatedAt time.Time     `json:"updated_at"`
}

// ExportJobStatus constants (the status column vocabulary, 0008 DDL).
const (
	ExportJobStatusPending = "pending"
	ExportJobStatusRunning = "running"
	ExportJobStatusDone    = "done"
	ExportJobStatusFailed  = "failed"
)

// ErrExportJobState is returned by CompleteExportJob when the job is no
// longer running (someone else finished or failed it first): the caller
// must roll the transaction back — the export rows for this job must not
// commit without the job row.
var ErrExportJobState = errors.New("memory/meta: export job is not in the running state")

// Store is the MemoryMetaStore contract: transaction / outbox_* /
// storage_ref_* / knowledge_*. The plain (non-Tx) methods each run on the
// pool; Tx is for writes that must commit together (a row plus its outbox
// event).
type Store interface {
	// Tx runs fn in one meta transaction; an error from fn rolls it back.
	Tx(ctx context.Context, fn func(h TxHandle) error) error

	// outbox_*
	// EnqueueEvent appends one event and returns its seq.
	EnqueueEvent(ctx context.Context, e Event) (int64, error)
	// PendingEvents returns the unpublished events in seq order; limit 0
	// means no limit.
	PendingEvents(ctx context.Context, limit int) ([]Event, error)

	// storage_ref_*
	UpsertStorageRef(ctx context.Context, r StorageRef) error
	GetStorageRef(ctx context.Context, objectKey, ownerType, ownerID string) (StorageRef, error)
	DeleteStorageRef(ctx context.Context, objectKey, ownerType, ownerID string) error
	// RefCountForObjectKey returns the number of storage_refs rows that
	// reference objectKey. storage_refs is the single reference source for
	// object-store GC (design 1412-02 L158): because the primary key is
	// (object_key, owner_type, owner_id), every row is one distinct owner
	// of that object, so COUNT(*) is exactly the per-owner count the
	// design's "count by owner_type/owner_id before blob deletion" rule
	// requires. A blob may be deleted only at count 0.
	RefCountForObjectKey(ctx context.Context, objectKey string) (int, error)

	// knowledge_* (anchor-local)
	UpsertKnowledgeNode(ctx context.Context, n KnowledgeNode) error
	UpsertKnowledgeEdge(ctx context.Context, e KnowledgeEdge) error
	ListKnowledgeNodes(ctx context.Context, anchor memory.Anchor) ([]KnowledgeNode, error)
	ListKnowledgeEdges(ctx context.Context, anchor memory.Anchor) ([]KnowledgeEdge, error)

	// memory_idempotency_*
	// LookupIdempotency returns the record stored under scopedKey
	// (memory.NewEntry.ScopedKey form); ok is false when no row exists.
	LookupIdempotency(ctx context.Context, scopedKey string) (IdempotencyRecord, bool, error)
	// RecordIdempotency stores the first-created entry record for
	// scopedKey. An identical existing row is a no-op; any other
	// existing row (the concurrent-create race) returns
	// ErrIdempotencyExists.
	RecordIdempotency(ctx context.Context, scopedKey string, anchor memory.Anchor, entryID, payloadHash string) error
	// DeleteIdempotency removes the record(s) pointing at (anchor, entryID)
	// so a forgotten entry's key is unknown again (Store contract).
	DeleteIdempotency(ctx context.Context, anchor memory.Anchor, entryID string) error

	// memory_promotions_*
	// RecordPromotion appends one promotion row and returns its id. The
	// (anchor, source_ref) pair is not unique in the schema; uniqueness
	// is the gateway's business rule (a source promotes once per anchor).
	RecordPromotion(ctx context.Context, p Promotion) (int64, error)
	// PromotionBySource returns the newest promotion recorded for
	// (anchor, sourceRef); ok is false when none exists.
	PromotionBySource(ctx context.Context, a memory.Anchor, sourceRef string) (Promotion, bool, error)
	// ListPromotions returns the anchor's promotion rows newest first;
	// limit 0 means no limit.
	ListPromotions(ctx context.Context, a memory.Anchor, limit int) ([]Promotion, error)

	// memory_export_jobs_* (design 1412-02 L158: the job table carries the
	// async export state; the blob itself goes to the object store, never
	// into the database).
	// CreateExportJob appends one pending job and returns its id.
	CreateExportJob(ctx context.Context, a memory.Anchor, format string, at time.Time) (int64, error)
	// GetExportJob returns the job row; sql.ErrNoRows when unknown.
	GetExportJob(ctx context.Context, id int64) (ExportJob, error)
	// PendingExportJobs returns the jobs still waiting for a worker,
	// oldest first; limit 0 means no limit.
	PendingExportJobs(ctx context.Context, limit int) ([]ExportJob, error)
	// ClaimExportJob moves one pending job to running. claimed is false
	// when another worker won the claim (the row left pending state);
	// sql.ErrNoRows when the id is unknown.
	ClaimExportJob(ctx context.Context, id int64, at time.Time) (claimed bool, err error)
	// LatestDoneExportJob returns the newest status=done job for the
	// anchor (highest id first); sql.ErrNoRows when the anchor has never
	// completed an export.
	LatestDoneExportJob(ctx context.Context, a memory.Anchor) (ExportJob, error)
	// memory_exports_*
	// RecordExport appends one completed-export row and returns its id.
	RecordExport(ctx context.Context, e Export) (int64, error)

	// outbox read/delivery (design 1412-02 §4.4 + L157: the worker delivers
	// rows with published_at IS NULL; failure -> attempts++/last_error).
	// EventsSince returns events with seq > since in ascending seq order, up
	// to limit rows (limit 0 = all). allowed==nil returns events for every
	// anchor (privileged caller); a non-nil allowed restricts the result to
	// those anchors (an empty list yields no rows).
	EventsSince(ctx context.Context, since int64, limit int, allowed []memory.Anchor) ([]Event, error)
	// MaxSeq returns the highest outbox seq (0 when the outbox is empty).
	MaxSeq(ctx context.Context) (int64, error)
	// MarkPublished stamps published_at on a still-pending row only
	// (published_at IS NULL), so a second pass never double-stamps.
	MarkPublished(ctx context.Context, seq int64, at time.Time) error
	// RecordDeliveryFailure records one failed delivery on a still-pending
	// row: attempts+1 and last_error. The row stays pending.
	RecordDeliveryFailure(ctx context.Context, seq int64, lastError string) error
}
