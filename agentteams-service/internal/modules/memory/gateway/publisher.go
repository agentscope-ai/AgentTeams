package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/meta"
)

// OutboxPublisher is the v1 outbox worker (design 1412-02 L157:
// "published_at IS NULL 由 worker 投递，失败 attempts++/last_error，不阻塞写").
//
// v1 has no external transport: the design names no sink, and the cursor
// read face (GET events, §4.4) is the delivery surface itself — a committed
// outbox row is readable from the moment of commit. "Delivering" a row
// therefore means validating its change fact against the §4.4 contract and
// stamping published_at. A row that fails validation keeps published_at
// NULL and accumulates attempts/last_error (design failure semantics);
// business writes are never blocked by the publisher.
type OutboxPublisher struct {
	Store OutboxStore
	// Interval between passes; the first pass runs immediately. <= 0
	// means DefaultPublishInterval.
	Interval time.Duration
	// Batch is the maximum rows handled per pass. <= 0 means
	// DefaultPublishBatch.
	Batch int
	// Now supplies the published_at stamp; nil means time.Now.
	Now func() time.Time
	// Log receives one line per failure (and pass-level errors); nil
	// disables logging.
	Log func(event string, kv ...any)
}

const (
	// DefaultPublishInterval is the v1 tick period (the design fixes no
	// value; 15s keeps lag small without hammering the mem pool).
	DefaultPublishInterval = 15 * time.Second
	// DefaultPublishBatch caps one pass so a backlog cannot starve a pass.
	DefaultPublishBatch = 50
)

// NewOutboxPublisher returns a publisher over store with v1 defaults.
func NewOutboxPublisher(store OutboxStore) *OutboxPublisher {
	return &OutboxPublisher{Store: store, Now: time.Now}
}

// Run blocks until ctx is canceled, delivering pending rows on each tick.
// It performs one immediate pass so a fresh service drains the existing
// backlog without waiting for the first tick.
func (p *OutboxPublisher) Run(ctx context.Context) {
	p.publishOnce(ctx)
	interval := p.Interval
	if interval <= 0 {
		interval = DefaultPublishInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.publishOnce(ctx)
		}
	}
}

// publishOnce delivers up to Batch pending rows in seq order. Errors are
// logged and never propagate: the loop keeps running.
func (p *OutboxPublisher) publishOnce(ctx context.Context) {
	batch := p.Batch
	if batch <= 0 {
		batch = DefaultPublishBatch
	}
	events, err := p.Store.PendingEvents(ctx, batch)
	if err != nil {
		p.log("outbox pass failed", "error", err.Error())
		return
	}
	now := p.Now()
	for _, e := range events {
		if err := validateEvent(e); err != nil {
			if uerr := p.Store.RecordDeliveryFailure(ctx, e.Seq, err.Error()); uerr != nil {
				p.log("outbox failure record failed", "seq", e.Seq, "error", uerr.Error())
			}
			p.log("outbox delivery failed", "seq", e.Seq, "event_type", e.EventType, "error", err.Error())
			continue
		}
		if err := p.Store.MarkPublished(ctx, e.Seq, now); err != nil {
			p.log("outbox publish stamp failed", "seq", e.Seq, "error", err.Error())
		}
	}
}

// validateEvent checks the checkable part of the §4.4 change-fact contract:
// a non-empty event type and aggregate identity, a valid anchor, and a
// payload that parses as a JSON object (ids/versions/summaries only).
func validateEvent(e meta.Event) error {
	if e.EventType == "" {
		return errors.New("event_type is empty")
	}
	if e.AggregateID == "" {
		return errors.New("aggregate_id is empty")
	}
	if !e.Anchor.Valid() {
		return fmt.Errorf("invalid anchor %s:%s", e.Anchor.Kind, e.Anchor.ID)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(e.Payload), &obj); err != nil {
		return fmt.Errorf("payload is not a JSON object: %v", err)
	}
	return nil
}

func (p *OutboxPublisher) log(event string, kv ...any) {
	if p.Log != nil {
		p.Log(event, kv...)
	}
}
