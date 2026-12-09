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
// entry, so it uses memory.entry.updated.
const (
	EventEntryCreated = "memory.entry.created"
	EventEntryUpdated = "memory.entry.updated"
	EventEntryDeleted = "memory.entry.deleted"
)

// OutboxTx is the transaction-scoped write surface the gateway needs. A
// meta.TxHandle satisfies it (EnqueueEvent runs on the same *sql.Tx as every
// other meta write in the transaction).
type OutboxTx interface {
	EnqueueEvent(ctx context.Context, e meta.Event) (int64, error)
}

// OutboxStore is the transaction seam for same-transaction outbox emission.
// NewOutboxStore adapts meta.Store: its Tx callback receives the concrete
// meta.TxHandle, which satisfies OutboxTx, so the event insert commits or
// rolls back together with the rest of the transaction.
type OutboxStore interface {
	Tx(ctx context.Context, fn func(tx OutboxTx) error) error
}

type outboxAdapter struct{ store meta.Store }

// NewOutboxStore returns the meta.Store-backed OutboxStore.
func NewOutboxStore(store meta.Store) OutboxStore { return &outboxAdapter{store: store} }

func (a *outboxAdapter) Tx(ctx context.Context, fn func(tx OutboxTx) error) error {
	return a.store.Tx(ctx, func(h meta.TxHandle) error { return fn(h) })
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
	return s.cfg.Meta.Tx(ctx, func(tx OutboxTx) error {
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
}
