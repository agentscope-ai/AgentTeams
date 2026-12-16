package gateway

import (
	"context"
	"encoding/json"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/meta"
)

// Memory outbox event types (0006-memory-outbox.sql). The gateway emits one
// event per successful content write; restore is an update of the tombstoned
// entry, so it uses memory.entry.updated. Promotion is the 1412 §5.3
// explicit act, so it gets its own event type (design event list).
const (
	EventEntryCreated     = "memory.entry.created"
	EventEntryUpdated     = "memory.entry.updated"
	EventEntryDeleted     = "memory.entry.deleted"
	EventPromotionCreated = "memory.promotion.created"
)

// OutboxTx is the transaction-scoped write surface the gateway needs. A
// meta.TxHandle satisfies it (EnqueueEvent and RecordPromotion run on the
// same *sql.Tx as every other meta write in the transaction).
type OutboxTx interface {
	EnqueueEvent(ctx context.Context, e meta.Event) (int64, error)
	// RecordPromotion appends one memory_promotions row in the same
	// transaction: the promotion audit record and its outbox event commit
	// or roll back together (written only on promote, never on ordinary
	// writes).
	RecordPromotion(ctx context.Context, p meta.Promotion) (int64, error)
}

// OutboxStore is the transaction seam for same-transaction outbox emission
// plus the cursor/publisher read surface (design 1412-02 §4.4).
// NewOutboxStore adapts meta.Store: its Tx callback receives the concrete
// meta.TxHandle, which satisfies OutboxTx, so the event insert commits or
// rolls back together with the rest of the transaction.
type OutboxStore interface {
	Tx(ctx context.Context, fn func(tx OutboxTx) error) error
	// PromotionBySource returns the newest promotion recorded for
	// (anchor, sourceRef); ok is false when none exists. It is the
	// gateway's "promoted once" business-rule lookup.
	PromotionBySource(ctx context.Context, anchor memory.Anchor, sourceRef string) (meta.Promotion, bool, error)
	// PendingEvents returns the unpublished events in seq order; limit 0
	// means no limit. The publisher consumes it.
	PendingEvents(ctx context.Context, limit int) ([]meta.Event, error)
	// EventsSince returns events with seq > since in ascending seq order,
	// up to limit rows (limit 0 = all). allowed==nil returns events for
	// every anchor (privileged caller); a non-nil allowed restricts the
	// result to those anchors (an empty list yields no rows).
	EventsSince(ctx context.Context, since int64, limit int, allowed []memory.Anchor) ([]meta.Event, error)
	// MaxSeq returns the highest outbox seq (0 when the outbox is empty).
	MaxSeq(ctx context.Context) (int64, error)
	// MarkPublished stamps published_at on a still-pending row only.
	MarkPublished(ctx context.Context, seq int64, at time.Time) error
	// RecordDeliveryFailure records one failed delivery on a still-pending
	// row: attempts+1 and last_error.
	RecordDeliveryFailure(ctx context.Context, seq int64, lastError string) error
}

type outboxAdapter struct{ store meta.Store }

// NewOutboxStore returns the meta.Store-backed OutboxStore.
func NewOutboxStore(store meta.Store) OutboxStore { return &outboxAdapter{store: store} }

func (ad *outboxAdapter) Tx(ctx context.Context, fn func(tx OutboxTx) error) error {
	return ad.store.Tx(ctx, func(h meta.TxHandle) error { return fn(h) })
}

func (ad *outboxAdapter) PromotionBySource(ctx context.Context, anchor memory.Anchor, sourceRef string) (meta.Promotion, bool, error) {
	return ad.store.PromotionBySource(ctx, anchor, sourceRef)
}

func (ad *outboxAdapter) PendingEvents(ctx context.Context, limit int) ([]meta.Event, error) {
	return ad.store.PendingEvents(ctx, limit)
}

func (ad *outboxAdapter) EventsSince(ctx context.Context, since int64, limit int, allowed []memory.Anchor) ([]meta.Event, error) {
	return ad.store.EventsSince(ctx, since, limit, allowed)
}

func (ad *outboxAdapter) MaxSeq(ctx context.Context) (int64, error) {
	return ad.store.MaxSeq(ctx)
}

func (ad *outboxAdapter) MarkPublished(ctx context.Context, seq int64, at time.Time) error {
	return ad.store.MarkPublished(ctx, seq, at)
}

func (ad *outboxAdapter) RecordDeliveryFailure(ctx context.Context, seq int64, lastError string) error {
	return ad.store.RecordDeliveryFailure(ctx, seq, lastError)
}

// promotionEventPayload is the compact change fact carried by a
// memory.promotion.created event: identity and audit pointers only, never
// full text and never credentials (design §4.4).
type promotionEventPayload struct {
	EventType string    `json:"event_type"`
	Anchor    string    `json:"anchor"`
	SourceRef string    `json:"source_ref"`
	EntryID   string    `json:"entry_id"`
	Revision  uint64    `json:"revision"`
	ETag      string    `json:"etag"`
	Actor     string    `json:"actor"`
	Timestamp time.Time `json:"timestamp"`
	ScopeID   string    `json:"scope_id"`
}

// entryEventPayload is the compact change fact carried by a memory entry
// event: identity, resulting revision/etag, timestamp and scope. Content never
// lives here (content authority is PowerContext), and there are no secrets.
type entryEventPayload struct {
	EventType string    `json:"event_type"`
	EntryID   string    `json:"entry_id"`
	Revision  uint64    `json:"revision"`
	ETag      string    `json:"etag"`
	Timestamp time.Time `json:"timestamp"`
	ScopeID   string    `json:"scope_id"`
}

// entryFact is the post-write state an event is built from.
type entryFact struct {
	id       string
	revision uint64
	etag     string
}

// writeWithEvent runs one successful content write and appends its outbox
// event inside the same meta transaction: the PC call happens inside the
// Tx callback, so a PC failure rolls the transaction back and appends
// nothing. Only committed facts are emitted.
func (s *Server) writeWithEvent(ctx context.Context, a memory.Anchor, scope, eventType string, op func() error, fact func() entryFact) error {
	err := s.cfg.Meta.Tx(ctx, func(tx OutboxTx) error {
		if err := op(); err != nil {
			return err
		}
		f := fact()
		now := time.Now().UTC()
		payload, err := json.Marshal(entryEventPayload{
			EventType: eventType,
			EntryID:   f.id,
			Revision:  f.revision,
			ETag:      f.etag,
			Timestamp: now,
			ScopeID:   scope,
		})
		if err != nil {
			return err
		}
		_, err = tx.EnqueueEvent(ctx, meta.Event{
			AggregateType: "entry",
			AggregateID:   f.id,
			Anchor:        a,
			EventType:     eventType,
			Payload:       string(payload),
			CreatedAt:     now,
		})
		return err
	})
	if err == nil {
		s.noteWrite(a)
	}
	return err
}
