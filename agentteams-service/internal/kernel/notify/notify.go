// Package notify implements the kernel notification pipeline: work.task_outbox
// rows are mapped to the 14 cross-language signals, fanned out through
// ops.notification_routes into durable ops.notification_deliveries, and
// delivered by channel adapters (webhook/log) or queued for an external
// adapter. It never mutates task business state.
package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/lease"
)

// Signal is one entry of the cross-language signal contract.
type Signal struct {
	Type        string `json:"type"`
	SourceEvent string `json:"source_event"`
	Level       string `json:"level"`
}

// signalCatalog is the 14-event contract list (plugins/.../signal-mapping.json
// v1.2); MapEvent only emits signals from this list.
var signalCatalog = []Signal{
	{"SIG-COMPLETE", "task_submitted", "info"},
	{"SIG-COMPLETE", "task_accepted", "info"},
	{"SIG-DECISION", "project_paused", "warn"},
	{"SIG-DECISION", "project_resumed", "info"},
	{"SIG-DECISION", "project_replanned", "warn"},
	{"SIG-DECISION", "task_cancelled", "error"},
	{"SIG-DECISION", "loop_iteration_finished", "info"},
	{"SIG-VERDICT", "loop_review_verdict", "warn"},
	{"SIG-ATTENTION", "attention_raised", "warn"},
	{"SIG-ATTENTION", "attention_resolved", "info"},
	{"SIG-ATTENTION", "attention_overdue", "error"},
	{"SIG-MISMATCH", "mismatch_recorded", "error"},
	{"SIG-CONTRACT", "contract_snapshot", "warn"},
	{"SIG-ARTIFACT", "artifact_delivered", "info"},
}

var eventKinds = map[string]Signal{
	"task.submit":                  {"SIG-COMPLETE", "task_submitted", "info"},
	"task.accept":                  {"SIG-COMPLETE", "task_accepted", "info"},
	"project.complete":             {"SIG-COMPLETE", "project_completed", "info"},
	"project.pause":                {"SIG-DECISION", "project_paused", "warn"},
	"project.resume":               {"SIG-DECISION", "project_resumed", "info"},
	"project.replan":               {"SIG-DECISION", "project_replanned", "warn"},
	"task.cancel":                  {"SIG-DECISION", "task_cancelled", "error"},
	"loop.iteration_finished":      {"SIG-DECISION", "loop_iteration_finished", "info"},
	"loop.trigger":                 {"SIG-ATTENTION", "attention_raised", "warn"},
	"loop.review_verdict":          {"SIG-VERDICT", "loop_review_verdict", "warn"},
	"task.block":                   {"SIG-ATTENTION", "attention_raised", "warn"},
	"task.approval_requested":      {"SIG-ATTENTION", "attention_raised", "warn"},
	"task.divergence":              {"SIG-MISMATCH", "mismatch_recorded", "error"},
	"task.unblocked":               {"SIG-ATTENTION", "attention_resolved", "info"},
	"task.attention_overdue":       {"SIG-ATTENTION", "attention_overdue", "error"},
	"task.approval_decided":        {"SIG-ATTENTION", "attention_resolved", "info"},
	"task.approval_expired":        {"SIG-ATTENTION", "attention_overdue", "error"},
	"task.lease_expired":           {"SIG-ATTENTION", "attention_overdue", "error"},
	"team.idle_stalled":            {"SIG-ATTENTION", "attention_overdue", "error"},
	"suspected_loop_fragmentation": {"SIG-ATTENTION", "attention_overdue", "error"},
	"task.artifact_registered":     {"SIG-ARTIFACT", "artifact_delivered", "info"},
}

// allowedSourceEvent covers contract entries that share one event_type with
// another source event (task_accepted/project_completed share SIG-COMPLETE).
var allowedSourceEvent = map[string]bool{
	"task_submitted": true, "task_accepted": true, "project_completed": true,
	"project_paused": true, "project_resumed": true, "project_replanned": true,
	"task_cancelled": true, "loop_iteration_finished": true, "loop_review_verdict": true,
	"attention_raised": true, "attention_resolved": true, "attention_overdue": true,
	"mismatch_recorded": true, "contract_snapshot": true, "artifact_delivered": true,
}

// ValidSignal reports whether sig is part of the 14-event contract.
func ValidSignal(sig Signal) bool {
	if !allowedSourceEvent[sig.SourceEvent] {
		return false
	}
	for _, s := range signalCatalog {
		if s.Type == sig.Type && s.Level == sig.Level {
			return true
		}
	}
	return false
}

// MapEvent maps a work.task_outbox event_kind to a Signal.
func MapEvent(kind string) (Signal, bool) { s, ok := eventKinds[kind]; return s, ok }

// Catalog returns the 14-event contract list.
func Catalog() []Signal { return append([]Signal(nil), signalCatalog...) }

// Route is one ops.notification_routes row.
type Route struct {
	RouteID    string
	ScopeType  string
	ScopeID    string
	EventKinds []string
	Channel    string
	Target     string
	Enabled    bool
}

// Delivery is one ops.notification_deliveries row.
type Delivery struct {
	DeliveryID  string
	EventID     string
	EventKind   string
	SignalType  string
	SourceEvent string
	Level       string
	SubjectType string
	SubjectID   string
	ProjectUID  string
	TaskID      string
	RouteID     string
	Channel     string
	Target      string
	Payload     json.RawMessage
	Status      string
	Attempts    int
	LastError   string
	NextRetryAt time.Time
	SentAt      time.Time
	CreatedAt   time.Time
}

// Store is the notification control-plane store (ops schema).
type Store struct {
	DB  *sql.DB
	Now func() time.Time
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// UpsertRoute creates or updates one route (route_id empty = create).
func (s *Store) UpsertRoute(ctx context.Context, r Route) (*Route, error) {
	if r.ScopeType == "" || r.Channel == "" {
		return nil, errors.New("notify: scope_type and channel are required")
	}
	now := s.now()
	if r.RouteID == "" {
		r.RouteID = NewID()
	}
	var kinds any
	if len(r.EventKinds) > 0 {
		raw, _ := json.Marshal(r.EventKinds)
		kinds = string(raw)
	}
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO notification_routes (route_id, scope_type, scope_id, event_kinds_json, channel, target, enabled, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE scope_type = VALUES(scope_type), scope_id = VALUES(scope_id), event_kinds_json = VALUES(event_kinds_json), channel = VALUES(channel), target = VALUES(target), enabled = VALUES(enabled), updated_at = VALUES(updated_at)",
		r.RouteID, r.ScopeType, r.ScopeID, kinds, r.Channel, nullStr(r.Target), r.Enabled, now, now); err != nil {
		return nil, fmt.Errorf("notify: upsert route: %w", err)
	}
	return &r, nil
}

// ListRoutes lists routes.
func (s *Store) ListRoutes(ctx context.Context, limit int) ([]*Route, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT route_id, scope_type, scope_id, event_kinds_json, channel, target, enabled FROM notification_routes ORDER BY created_at LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Route
	for rows.Next() {
		r := &Route{}
		var kinds []byte
		var target sql.NullString
		if err := rows.Scan(&r.RouteID, &r.ScopeType, &r.ScopeID, &kinds, &r.Channel, &target, &r.Enabled); err != nil {
			return nil, err
		}
		r.Target = target.String
		if len(kinds) > 0 {
			_ = json.Unmarshal(kinds, &r.EventKinds)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) matchRoutes(ctx context.Context, projectUID, teamUID, eventKind string) ([]*Route, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT route_id, scope_type, scope_id, event_kinds_json, channel, target, enabled FROM notification_routes WHERE enabled = 1 AND (scope_type = 'global' OR (scope_type = 'project' AND scope_id = ?) OR (scope_type = 'team' AND scope_id = ?))", projectUID, teamUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Route
	for rows.Next() {
		r := &Route{}
		var kinds []byte
		var target sql.NullString
		if err := rows.Scan(&r.RouteID, &r.ScopeType, &r.ScopeID, &kinds, &r.Channel, &target, &r.Enabled); err != nil {
			return nil, err
		}
		r.Target = target.String
		if len(kinds) > 0 {
			_ = json.Unmarshal(kinds, &r.EventKinds)
			allowed := false
			for _, k := range r.EventKinds {
				if k == eventKind {
					allowed = true
					break
				}
			}
			if !allowed {
				continue
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Channel delivers one notification.
type Channel interface {
	Name() string
	Send(ctx context.Context, target string, msg Message) error
}

// Message is the JSON body delivered by channels.
type Message struct {
	Signal      Signal          `json:"signal"`
	EventKind   string          `json:"event_kind"`
	EventID     string          `json:"event_id"`
	SubjectType string          `json:"subject_type"`
	SubjectID   string          `json:"subject_id"`
	ProjectUID  string          `json:"project_uid,omitempty"`
	TaskID      string          `json:"task_id,omitempty"`
	Payload     json.RawMessage `json:"payload"`
}

// WebhookChannel POSTs the message JSON to the route target.
type WebhookChannel struct{ Client *http.Client }

func (c *WebhookChannel) Name() string { return "webhook" }
func (c *WebhookChannel) Send(ctx context.Context, target string, msg Message) error {
	if strings.TrimSpace(target) == "" {
		return errors.New("notify: webhook target is empty")
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("notify: webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// LogChannel writes the message to the service log (CLI inbox fallback).
type LogChannel struct{ Log *slog.Logger }

func (c *LogChannel) Name() string { return "log" }
func (c *LogChannel) Send(_ context.Context, _ string, msg Message) error {
	if c.Log != nil {
		c.Log.Info("notification", "signal", msg.Signal.Type, "event_kind", msg.EventKind, "subject_id", msg.SubjectID, "level", msg.Signal.Level)
	}
	return nil
}

// Publisher drains work.task_outbox and delivers notifications.
type Publisher struct {
	Work *sql.DB
	Ops  *sql.DB
	// Paused, when set and true, skips the publish tick (module upgrade window).
	Paused         func(ctx context.Context) bool
	Leases         *lease.Store
	Holder         string
	Channels       map[string]Channel
	Now            func() time.Time
	Log            *slog.Logger
	DefaultChannel string
	DefaultTarget  string
	MaxAttempts    int
	// Jitter adds a uniform random delay in [0, d] to the computed retry
	// backoff (upstream retry.json full jitter). Tests set it to zero.
	Jitter func(time.Duration) time.Duration
}

// Stats is one publisher pass.
type Stats struct {
	Dispatched int `json:"dispatched"`
	Sent       int `json:"sent"`
	Retried    int `json:"retried"`
	Dead       int `json:"dead"`
	Unknown    int `json:"unknown"`
}

const (
	defaultQueueRoute   = "00000000000000000000000001"
	deliveryMaxAttempts = 5
	retryInitialDelay   = 2 * time.Second
	retryMaxDelay       = 60 * time.Second
)

// PublishOnce acquires the ScopeTaskForgeNotify lease (each role keeps its own
// scope; the shared taskforge:write scope would starve the other roles), fans
// out pending task_outbox rows into deliveries and drains due deliveries.
func (p *Publisher) PublishOnce(ctx context.Context) (Stats, error) {
	if p.Paused != nil && p.Paused(ctx) {
		return Stats{}, nil
	}
	st := Stats{}
	if p.Work == nil || p.Ops == nil {
		return st, nil
	}
	if p.Leases != nil {
		ok, err := p.Leases.Acquire(ctx, lease.ScopeTaskForgeNotify, p.Holder, 15*time.Second)
		if err != nil {
			return st, err
		}
		if !ok {
			return st, nil
		}
	}
	now := p.now()
	rows, err := p.Work.QueryContext(ctx, "SELECT id, project_uid, COALESCE(task_id,''), event_kind, payload_json FROM task_outbox WHERE status = 'pending' AND available_at <= ? ORDER BY created_at LIMIT 50", now)
	if err != nil {
		return st, fmt.Errorf("notify: scan outbox: %w", err)
	}
	type row struct {
		id, project, task, kind string
		payload                 []byte
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.project, &r.task, &r.kind, &r.payload); err != nil {
			rows.Close()
			return st, err
		}
		list = append(list, r)
	}
	rows.Close()
	store := &Store{DB: p.Ops, Now: p.Now}
	for _, r := range list {
		if err := p.dispatch(ctx, store, r.id, r.project, r.task, r.kind, r.payload, now, &st); err != nil {
			return st, err
		}
	}
	if err := p.deliverDue(ctx, store, now, &st); err != nil {
		return st, err
	}
	return st, nil
}

func (p *Publisher) dispatch(ctx context.Context, store *Store, rowID, projectUID, taskID, kind string, payload []byte, now time.Time, st *Stats) error {
	sig, ok := MapEvent(kind)
	if !ok {
		if _, err := p.Work.ExecContext(ctx, "UPDATE task_outbox SET status = 'dropped', attempts = attempts + 1, updated_at = ? WHERE id = ?", now, rowID); err != nil {
			return err
		}
		st.Unknown++
		return nil
	}
	teamUID := ""
	if taskID != "" {
		_ = p.Work.QueryRowContext(ctx, "SELECT COALESCE(executing_team_id,'') FROM tasks WHERE id = ?", taskID).Scan(&teamUID)
	}
	eventID := outboxEventID(sig, teamUID, projectUID, taskID, payload)
	routes, err := store.matchRoutes(ctx, projectUID, teamUID, kind)
	if err != nil {
		return err
	}
	if len(routes) == 0 {
		routes = []*Route{{RouteID: defaultQueueRoute, Channel: "queue", Target: ""}}
		if p.DefaultChannel != "" {
			routes = []*Route{{RouteID: defaultQueueRoute, Channel: p.DefaultChannel, Target: p.DefaultTarget}}
		}
	}
	for _, r := range routes {
		subjectType, subjectID := "task", taskID
		if taskID == "" {
			subjectType, subjectID = "project", projectUID
		}
		if _, err := store.insertDelivery(ctx, Delivery{
			EventID: eventID, EventKind: kind, SignalType: sig.Type, SourceEvent: sig.SourceEvent, Level: sig.Level,
			SubjectType: subjectType, SubjectID: subjectID, ProjectUID: projectUID, TaskID: taskID,
			RouteID: r.RouteID, Channel: r.Channel, Target: r.Target, Payload: payload, Status: "pending",
		}, now); err != nil {
			return err
		}
	}
	if _, err := p.Work.ExecContext(ctx, "UPDATE task_outbox SET status = 'dispatched', attempts = attempts + 1, dispatched_at = ?, updated_at = ? WHERE id = ?", now, now, rowID); err != nil {
		return err
	}
	st.Dispatched++
	return nil
}

func (p *Publisher) deliverDue(ctx context.Context, store *Store, now time.Time, st *Stats) error {
	rows, err := p.Ops.QueryContext(ctx, "SELECT delivery_id, event_id, event_kind, signal_type, source_event, level, subject_type, subject_id, COALESCE(project_uid,''), COALESCE(task_id,''), COALESCE(route_id,''), channel, COALESCE(target,''), payload_json, attempts FROM notification_deliveries WHERE status = 'pending' AND (next_retry_at IS NULL OR next_retry_at <= ?) ORDER BY created_at LIMIT 50", now)
	if err != nil {
		return fmt.Errorf("notify: scan deliveries: %w", err)
	}
	var list []*Delivery
	for rows.Next() {
		d := &Delivery{}
		if err := rows.Scan(&d.DeliveryID, &d.EventID, &d.EventKind, &d.SignalType, &d.SourceEvent, &d.Level, &d.SubjectType, &d.SubjectID, &d.ProjectUID, &d.TaskID, &d.RouteID, &d.Channel, &d.Target, &d.Payload, &d.Attempts); err != nil {
			rows.Close()
			return err
		}
		list = append(list, d)
	}
	rows.Close()
	for _, d := range list {
		ch := p.Channels[d.Channel]
		if ch == nil || d.Channel == "queue" {
			// External channel adapter (controller) pulls queued deliveries.
			if _, err := p.Ops.ExecContext(ctx, "UPDATE notification_deliveries SET status = 'queued', updated_at = ? WHERE delivery_id = ?", now, d.DeliveryID); err != nil {
				return err
			}
			continue
		}
		msg := Message{Signal: Signal{Type: d.SignalType, SourceEvent: d.SourceEvent, Level: d.Level}, EventKind: d.EventKind, EventID: d.EventID, SubjectType: d.SubjectType, SubjectID: d.SubjectID, ProjectUID: d.ProjectUID, TaskID: d.TaskID, Payload: d.Payload}
		attempts := d.Attempts + 1
		sendErr := ch.Send(ctx, d.Target, msg)
		if sendErr == nil {
			if _, err := p.Ops.ExecContext(ctx, "UPDATE notification_deliveries SET status = 'sent', attempts = ?, sent_at = ?, updated_at = ? WHERE delivery_id = ?", attempts, now, now, d.DeliveryID); err != nil {
				return err
			}
			st.Sent++
			continue
		}
		if attempts >= p.maxAttempts() {
			if _, err := p.Ops.ExecContext(ctx, "UPDATE notification_deliveries SET status = 'dead', attempts = ?, last_error = ?, updated_at = ? WHERE delivery_id = ?", attempts, cut(sendErr.Error(), 1000), now, d.DeliveryID); err != nil {
				return err
			}
			st.Dead++
			continue
		}
		backoff := p.retryDelay(attempts)
		if _, err := p.Ops.ExecContext(ctx, "UPDATE notification_deliveries SET status = 'pending', attempts = ?, last_error = ?, next_retry_at = ?, updated_at = ? WHERE delivery_id = ?", attempts, cut(sendErr.Error(), 1000), now.Add(backoff), now, d.DeliveryID); err != nil {
			return err
		}
		st.Retried++
	}
	return nil
}

// retryDelay is the upstream retry.json policy: 2s initial, factor 2, cap
// 60s, plus full jitter (uniform [0, backoff] added) when configured.
func (p *Publisher) retryDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	backoff := retryInitialDelay
	for i := 1; i < attempts && backoff < retryMaxDelay; i++ {
		backoff *= 2
	}
	if backoff > retryMaxDelay {
		backoff = retryMaxDelay
	}
	jitter := p.Jitter
	if jitter == nil {
		jitter = fullJitter
	}
	backoff += jitter(backoff)
	return backoff
}

// fullJitter returns a uniform random delay in [0, d].
func fullJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(d)))
	if err != nil {
		return 0
	}
	return time.Duration(n.Int64())
}

func (p *Publisher) maxAttempts() int {
	if p.MaxAttempts > 0 {
		return p.MaxAttempts
	}
	return deliveryMaxAttempts
}

func (p *Publisher) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

// Run drains the outbox every interval.
func (p *Publisher) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := p.PublishOnce(ctx); err != nil && p.Log != nil {
				p.Log.Warn("notify publisher pass failed", "err", err)
			}
		}
	}
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewID returns a 26-character ULID (48-bit ms + 80-bit random).
func NewID() string {
	ms := uint64(time.Now().UnixMilli())
	var b [26]byte
	for i := 9; i >= 0; i-- {
		b[i] = crockford[ms&31]
		ms >>= 5
	}
	var rnd [10]byte
	_, _ = rand.Read(rnd[:])
	for i := 0; i < 16; i++ {
		var v byte
		if i%2 == 0 {
			v = rnd[i/2] >> 5
		} else {
			v = rnd[i/2] & 31
		}
		b[10+i] = crockford[v]
	}
	return string(b[:])
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// insertDelivery is idempotent on (event_id, route_id).
func (s *Store) insertDelivery(ctx context.Context, d Delivery, now time.Time) (bool, error) {
	id := NewID()
	var route any
	if d.RouteID != "" {
		route = d.RouteID
	}
	var project any
	if d.ProjectUID != "" {
		project = d.ProjectUID
	}
	var task any
	if d.TaskID != "" {
		task = d.TaskID
	}
	status := "pending"
	res, err := s.DB.ExecContext(ctx, `INSERT IGNORE INTO notification_deliveries (delivery_id, event_id, event_kind, signal_type, source_event, level, subject_type, subject_id, project_uid, task_id, route_id, channel, target, payload_json, status, attempts, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		id, d.EventID, d.EventKind, d.SignalType, d.SourceEvent, d.Level, d.SubjectType, d.SubjectID, project, task, route, d.Channel, nullStr(d.Target), []byte(d.Payload), status, now, now)
	if err != nil {
		return false, fmt.Errorf("notify: insert delivery: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListDeliveries lists deliveries by status (empty = all, newest first).
func (s *Store) ListDeliveries(ctx context.Context, status string, limit int) ([]*Delivery, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	q := "SELECT delivery_id, event_id, event_kind, signal_type, source_event, level, subject_type, subject_id, COALESCE(project_uid,''), COALESCE(task_id,''), COALESCE(route_id,''), channel, COALESCE(target,''), payload_json, status, attempts, COALESCE(last_error,''), next_retry_at, sent_at, created_at FROM notification_deliveries WHERE 1=1"
	args := []any{}
	if status != "" {
		q += " AND status = ?"
		args = append(args, status)
	}
	q += " ORDER BY created_at DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Delivery
	for rows.Next() {
		d := &Delivery{}
		var pr, sr sql.NullTime
		if err := rows.Scan(&d.DeliveryID, &d.EventID, &d.EventKind, &d.SignalType, &d.SourceEvent, &d.Level, &d.SubjectType, &d.SubjectID, &d.ProjectUID, &d.TaskID, &d.RouteID, &d.Channel, &d.Target, &d.Payload, &d.Status, &d.Attempts, &d.LastError, &pr, &sr, &d.CreatedAt); err != nil {
			return nil, err
		}
		if pr.Valid {
			d.NextRetryAt = pr.Time
		}
		if sr.Valid {
			d.SentAt = sr.Time
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// AckDelivery lets an external channel adapter acknowledge a queued/pending
// delivery (status sent|dead|acked).
func (s *Store) AckDelivery(ctx context.Context, deliveryID, status string) error {
	switch status {
	case "sent", "dead", "acked":
	default:
		return errors.New("notify: ack status must be sent|dead|acked")
	}
	now := s.now()
	res, err := s.DB.ExecContext(ctx, "UPDATE notification_deliveries SET status = ?, sent_at = COALESCE(sent_at, ?), updated_at = ? WHERE delivery_id = ? AND status IN ('pending','queued')", status, now, now, deliveryID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}
