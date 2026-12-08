package outbox

// The ops.module_outbox publisher (MFGraph M1.0a W5).
//
// Modules write host events into ops.module_outbox in the same transaction as
// their business write (a forwarder inside the module process; 0029). This
// publisher is the host-side consumer seam for that table: it reads pending
// rows in id order, validates them, hands them to a sink (this round: the
// kernel log only, no Matrix/notify chain) and records
// status/attempts/published_at/last_error.
//
// Contract points from the MFGraph memo that shape this code:
//   - read by ops.module_outbox.id, never by created_at as a cursor: a
//     transaction that committed later can carry an earlier created_at, so a
//     created_at cursor could miss rows (§4.5);
//   - at-least-once delivery; consumers dedupe by the envelope event_id and
//     the table keeps a unique index on it (§4.4);
//   - one writer: the publisher holds a runtime lease, so replica instances
//     do not both mark rows (§4.5 single writer, multi-instance is M1.0b);
//   - a stalled forwarder shows up inside the module's /readyz body (the
//     kernel readiness monitor reads it); this publisher's own stall signal
//     is its consecutive-error state.
//
// Scope note: this is the "minimum publisher" of M1.0a — pending -> published
// plus logs. It does not write ops.audit_events (audit_events.actor_id is
// VARCHAR(128) and a 255-byte actor ref must not be truncated); the full
// Matrix/notify delivery chain is a later milestone.

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/config"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/opsqual"
)

const (
	// ModuleOutboxEventModule is the only module this publisher consumes in
	// M1.0a.
	ModuleOutboxEventModule = "mfgraph"
	// ModuleOutboxEventKindPrefix is the registered event vocabulary prefix.
	ModuleOutboxEventKindPrefix = "mfgraph."
	// ModuleOutboxLeaseScope serialises the publisher across replicas.
	ModuleOutboxLeaseScope = "module-outbox:mfgraph"

	moduleOutboxStatusPending   = "pending"
	moduleOutboxStatusPublished = "published"
	moduleOutboxStatusFailed    = "failed"

	// defaultModuleOutboxBatch is the per-tick read size (the module's own
	// forwarder uses 100; matching it keeps one backlog drain cycle simple).
	defaultModuleOutboxBatch = 100
	// defaultModuleOutboxInterval is the poll period.
	defaultModuleOutboxInterval = 2 * time.Second
	// moduleOutboxLeaseTTL is renewed on every tick; a crashed publisher is
	// replaced after the TTL.
	moduleOutboxLeaseTTL = 30 * time.Second
	// moduleOutboxStalledAfter is the number of consecutive failed polls
	// after which Status reports Stalled (visible in logs).
	moduleOutboxStalledAfter = 5
)

// ModuleEvent is one pending row of ops.module_outbox plus its parsed
// envelope. Scope/actor columns are recorded for observability only; trust
// decisions use the envelope.
type ModuleEvent struct {
	ID        int64
	EventID   string
	Module    string
	EventKind string
	ScopeKind string
	ScopeID   string
	ActorType string
	ActorID   string
	Payload   json.RawMessage
	Attempts  int
	Envelope  ModuleEnvelope
}

// ModuleEnvelope is the validated v1 event envelope (MFGraph memo §4.2). It
// carries no tenant, by contract; unknown fields are ignored by the host but
// stay intact in the row's payload_json.
type ModuleEnvelope struct {
	V          int             `json:"v"`
	EventID    string          `json:"event_id"`
	OccurredAt string          `json:"occurred_at"`
	ProjectID  string          `json:"project_id"`
	Actor      json.RawMessage `json:"actor,omitempty"`
}

// ModuleEventSink delivers one validated event. The production sink is the
// kernel log (minimum publisher); tests inject failures.
type ModuleEventSink interface {
	PublishModuleEvent(ctx context.Context, ev ModuleEvent) error
}

// LogModuleEventSink logs one event line per published event. It deliberately
// does not copy the whole payload into logs: the envelope carries identity
// refs, nothing else is needed for the minimum publisher.
type LogModuleEventSink struct {
	Log *slog.Logger
}

// PublishModuleEvent implements ModuleEventSink.
func (s *LogModuleEventSink) PublishModuleEvent(_ context.Context, ev ModuleEvent) error {
	lg := s.Log
	if lg == nil {
		lg = slog.Default()
	}
	lg.Info("module event published",
		"module", ev.Module,
		"event_kind", ev.EventKind,
		"event_id", ev.EventID,
		"scope_kind", ev.ScopeKind,
		"scope_id", ev.ScopeID,
		"actor_type", ev.ActorType,
		"actor_id", ev.ActorID,
		"attempts", ev.Attempts,
	)
	return nil
}

// ModuleLease is the single-writer lease surface (*lease.Store satisfies it).
type ModuleLease interface {
	Acquire(ctx context.Context, scope, holder string, ttl time.Duration) (bool, error)
}

// ModulePublisherStatus is the observable publisher state.
type ModulePublisherStatus struct {
	LastTickAt          time.Time
	LastError           string
	ConsecutiveFailures int
	Stalled             bool
	Published           int64
	Retried             int64
	Failed              int64
	Skipped             int64
}

// ModulePublisher consumes ops.module_outbox for one module.
type ModulePublisher struct {
	// DB is the ops pool (reads/writes ops.module_outbox outside a business
	// transaction).
	DB *sql.DB
	// Sink delivers a validated event; nil = log sink.
	Sink ModuleEventSink
	// Lease is the single-writer lease; nil means run without a writer guard
	// (single-instance dev only) and is logged once at startup.
	Lease ModuleLease
	// LeaseScope/LeaseHolder identify the writer.
	LeaseScope  string
	LeaseHolder string
	// Module/EventKindPrefix are the validated row identity (defaults:
	// mfgraph / "mfgraph.").
	Module          string
	EventKindPrefix string
	// Interval is the poll period (0 = 2s).
	Interval time.Duration
	// Batch is the per-tick read size (0 = 100).
	Batch int
	// MaxAttempts is the dead-letter threshold (0 = config.MaxOutboxAttempts).
	MaxAttempts int
	// Now is the clock (nil = time.Now, UTC).
	Now func() time.Time
	// Log is the logger (nil = slog.Default).
	Log *slog.Logger

	mu     sync.Mutex
	status ModulePublisherStatus
}

// ModuleOutboxColumns is the read column list (kept in one place so tests and
// the scanner agree).
const ModuleOutboxColumns = "id, event_id, module, event_kind, scope_kind, scope_id, actor_type, actor_id, payload_json, attempts"

func pendingModuleOutboxSQL() string {
	return "SELECT " + ModuleOutboxColumns + " FROM " + opsqual.Table("module_outbox") +
		" WHERE module = ? AND status = '" + moduleOutboxStatusPending + "' AND available_at <= UTC_TIMESTAMP(6) ORDER BY id ASC LIMIT ?"
}

func markModuleOutboxPublishedSQL() string {
	return "UPDATE " + opsqual.Table("module_outbox") +
		" SET status = '" + moduleOutboxStatusPublished + "', attempts = attempts + 1, published_at = ?, last_error = NULL, updated_at = ? WHERE id = ? AND status = '" + moduleOutboxStatusPending + "'"
}

func markModuleOutboxRetrySQL() string {
	return "UPDATE " + opsqual.Table("module_outbox") +
		" SET attempts = attempts + 1, available_at = ?, last_error = ?, updated_at = ? WHERE id = ? AND status = '" + moduleOutboxStatusPending + "'"
}

func markModuleOutboxFailedSQL() string {
	return "UPDATE " + opsqual.Table("module_outbox") +
		" SET status = '" + moduleOutboxStatusFailed + "', attempts = attempts + 1, last_error = ?, updated_at = ? WHERE id = ? AND status = '" + moduleOutboxStatusPending + "'"
}

func (p *ModulePublisher) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

func (p *ModulePublisher) logger() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

func (p *ModulePublisher) interval() time.Duration {
	if p.Interval > 0 {
		return p.Interval
	}
	return defaultModuleOutboxInterval
}

func (p *ModulePublisher) batch() int {
	if p.Batch > 0 {
		return p.Batch
	}
	return defaultModuleOutboxBatch
}

func (p *ModulePublisher) maxAttempts() int {
	if p.MaxAttempts > 0 {
		return p.MaxAttempts
	}
	return config.MaxOutboxAttempts
}

func (p *ModulePublisher) module() string {
	if m := strings.TrimSpace(p.Module); m != "" {
		return m
	}
	return ModuleOutboxEventModule
}

func (p *ModulePublisher) kindPrefix() string {
	if k := p.EventKindPrefix; k != "" {
		return k
	}
	return ModuleOutboxEventKindPrefix
}

func (p *ModulePublisher) scope() string {
	if s := p.LeaseScope; s != "" {
		return s
	}
	return ModuleOutboxLeaseScope
}

// Status returns the observable publisher state.
func (p *ModulePublisher) Status() ModulePublisherStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status
}

func (p *ModulePublisher) update(fn func(*ModulePublisherStatus)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn(&p.status)
}

// Run polls immediately, then every Interval until ctx is cancelled.
func (p *ModulePublisher) Run(ctx context.Context) {
	if p.Lease == nil {
		p.logger().Warn("module outbox publisher runs without a single-writer lease (single-instance only)")
	}
	p.tick(ctx)
	ticker := time.NewTicker(p.interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.tick(ctx)
		}
	}
}

func (p *ModulePublisher) tick(ctx context.Context) {
	published, err := p.Tick(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		p.update(func(st *ModulePublisherStatus) {
			st.LastTickAt = p.now()
			st.LastError = err.Error()
			st.ConsecutiveFailures++
			st.Stalled = st.ConsecutiveFailures >= moduleOutboxStalledAfter
		})
		lg := p.logger()
		if p.Status().Stalled {
			lg.Error("module outbox publisher stalled: ops.module_outbox cannot be read or updated", "err", err, "consecutive_failures", p.Status().ConsecutiveFailures)
		} else {
			lg.Warn("module outbox publisher tick failed", "err", err)
		}
		return
	}
	wasStalled := p.Status().Stalled
	p.update(func(st *ModulePublisherStatus) {
		st.LastTickAt = p.now()
		st.LastError = ""
		st.ConsecutiveFailures = 0
		st.Stalled = false
	})
	if wasStalled {
		p.logger().Info("module outbox publisher resumed")
	}
	if published > 0 {
		p.logger().Info("module outbox events published", "count", published)
	}
}

// Tick performs one poll and reports how many events were published. Rows are
// read in id order; invalid rows are dead-lettered, sink failures are retried
// with backoff, and the rest of the batch keeps going. An infrastructure
// error (select/update) aborts the tick, because the state on disk is then
// unknown.
func (p *ModulePublisher) Tick(ctx context.Context) (int, error) {
	if p == nil || p.DB == nil {
		return 0, errors.New("outbox: module publisher has no ops pool")
	}
	now := p.now()
	if p.Lease != nil {
		holder := p.LeaseHolder
		if holder == "" {
			holder = "module-outbox-publisher"
		}
		ok, err := p.Lease.Acquire(ctx, p.scope(), holder, moduleOutboxLeaseTTL)
		if err != nil {
			return 0, fmt.Errorf("outbox: module publisher lease: %w", err)
		}
		if !ok {
			return 0, nil // another replica is the writer
		}
	}
	rows, err := p.DB.QueryContext(ctx, pendingModuleOutboxSQL(), p.module(), int64(p.batch()))
	if err != nil {
		return 0, fmt.Errorf("outbox: select pending module events: %w", err)
	}
	var batch []ModuleEvent
	for rows.Next() {
		var ev ModuleEvent
		var actorType, actorID sql.NullString
		var payload []byte
		if err := rows.Scan(&ev.ID, &ev.EventID, &ev.Module, &ev.EventKind, &ev.ScopeKind, &ev.ScopeID, &actorType, &actorID, &payload, &ev.Attempts); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("outbox: scan pending module event: %w", err)
		}
		ev.ActorType, ev.ActorID = actorType.String, actorID.String
		ev.Payload = payload
		batch = append(batch, ev)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("outbox: read pending module events: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("outbox: close pending module events: %w", err)
	}

	published := 0
	for _, ev := range batch {
		ok, err := p.publishOne(ctx, ev, now)
		if err != nil {
			return published, err
		}
		if ok {
			published++
		}
	}
	return published, nil
}

// publishOne validates and delivers one row, then records the outcome.
// Invalid rows can never become deliverable: they are marked failed
// immediately instead of burning retries. Sink failures are retried with
// backoff until MaxAttempts, then dead-lettered.
func (p *ModulePublisher) publishOne(ctx context.Context, ev ModuleEvent, now time.Time) (bool, error) {
	env, vErr := validateModuleEvent(ev, p.module(), p.kindPrefix())
	if vErr != nil {
		p.update(func(st *ModulePublisherStatus) { st.Failed++ })
		p.logger().Error("module outbox event is undeliverable; dead-lettering",
			"id", ev.ID, "event_id", ev.EventID, "event_kind", ev.EventKind, "err", vErr)
		return false, p.markFailed(ctx, ev, now, vErr)
	}
	ev.Envelope = env
	var sink ModuleEventSink = p.Sink
	if sink == nil {
		sink = &LogModuleEventSink{Log: p.logger()}
	}
	if dErr := sink.PublishModuleEvent(ctx, ev); dErr != nil {
		attempts := ev.Attempts + 1
		if attempts >= p.maxAttempts() {
			p.update(func(st *ModulePublisherStatus) { st.Failed++ })
			p.logger().Error("module outbox event exhausted its retries; dead-lettering",
				"id", ev.ID, "event_id", ev.EventID, "event_kind", ev.EventKind, "attempts", attempts, "err", dErr)
			return false, p.markFailed(ctx, ev, now, dErr)
		}
		p.update(func(st *ModulePublisherStatus) { st.Retried++ })
		p.logger().Warn("module outbox event delivery failed; retrying",
			"id", ev.ID, "event_id", ev.EventID, "event_kind", ev.EventKind, "attempts", attempts, "err", dErr)
		return false, p.markRetry(ctx, ev, now, attempts, dErr)
	}
	if err := p.markPublished(ctx, ev, now); err != nil {
		return false, err
	}
	p.update(func(st *ModulePublisherStatus) { st.Published++ })
	return true, nil
}

func (p *ModulePublisher) markPublished(ctx context.Context, ev ModuleEvent, now time.Time) error {
	res, err := p.DB.ExecContext(ctx, markModuleOutboxPublishedSQL(), now, now, ev.ID)
	if err != nil {
		return fmt.Errorf("outbox: mark module event %d published: %w", ev.ID, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("outbox: module event %d is no longer pending", ev.ID)
	}
	return nil
}

func (p *ModulePublisher) markRetry(ctx context.Context, ev ModuleEvent, now time.Time, attempts int, cause error) error {
	next := now.Add(backoff(int64(attempts)))
	if _, err := p.DB.ExecContext(ctx, markModuleOutboxRetrySQL(), next, truncateLastError(cause), now, ev.ID); err != nil {
		return fmt.Errorf("outbox: mark module event %d retry: %w", ev.ID, err)
	}
	return nil
}

func (p *ModulePublisher) markFailed(ctx context.Context, ev ModuleEvent, now time.Time, cause error) error {
	if _, err := p.DB.ExecContext(ctx, markModuleOutboxFailedSQL(), truncateLastError(cause), now, ev.ID); err != nil {
		return fmt.Errorf("outbox: mark module event %d failed: %w", ev.ID, err)
	}
	return nil
}

// validateModuleEvent checks everything the host can check without trusting
// the row's scope/actor columns: module identity, event-kind prefix, JSON
// envelope shape, v1, event_id derivation, and row<->envelope event_id
// agreement (the table's unique index is the dedupe contract). It returns a
// deliveryError for nothing: any failure here is permanent.
func validateModuleEvent(ev ModuleEvent, module, kindPrefix string) (ModuleEnvelope, error) {
	if ev.Module != module {
		return ModuleEnvelope{}, fmt.Errorf("row module %q is not %q", ev.Module, module)
	}
	if !strings.HasPrefix(ev.EventKind, kindPrefix) {
		return ModuleEnvelope{}, fmt.Errorf("event_kind %q does not start with %q", ev.EventKind, kindPrefix)
	}
	var env ModuleEnvelope
	if len(ev.Payload) == 0 {
		return ModuleEnvelope{}, errors.New("payload_json is empty")
	}
	if err := json.Unmarshal(ev.Payload, &env); err != nil {
		return ModuleEnvelope{}, fmt.Errorf("payload_json is not a JSON object: %w", err)
	}
	if env.V != 1 {
		return ModuleEnvelope{}, fmt.Errorf("payload_json.v is %d, want 1", env.V)
	}
	if env.EventID == "" || len(env.EventID) != 64 {
		return ModuleEnvelope{}, fmt.Errorf("payload_json.event_id %q is not 64 hex digits", env.EventID)
	}
	if _, err := hex.DecodeString(env.EventID); err != nil {
		return ModuleEnvelope{}, fmt.Errorf("payload_json.event_id is not hex: %w", err)
	}
	if ev.EventID != env.EventID {
		return ModuleEnvelope{}, fmt.Errorf("row event_id %q does not match payload event_id %q", ev.EventID, env.EventID)
	}
	if strings.TrimSpace(env.ProjectID) == "" {
		return ModuleEnvelope{}, errors.New("payload_json.project_id is empty")
	}
	return env, nil
}
