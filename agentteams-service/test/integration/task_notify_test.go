//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/lease"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/notify"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func newNotifyPublisher(s *task.Store, now *time.Time, channels map[string]notify.Channel) *notify.Publisher {
	return &notify.Publisher{
		Work: s.DB, Ops: s.Ops,
		Leases:   &lease.Store{DB: s.Ops, Now: func() time.Time { return *now }},
		Holder:   "notify-test",
		Channels: channels,
		Jitter:   func(time.Duration) time.Duration { return 0 },
		Now:      func() time.Time { return *now },
	}
}

func TestNotifyPublisherDispatchDeliverRetry(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return base }
	if _, err := s.Ops.ExecContext(ctx, "DELETE FROM runtime_leases WHERE scope = ?", lease.ScopeTaskForgeWrite); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ops.ExecContext(ctx, "DELETE FROM notification_routes"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ops.ExecContext(ctx, "DELETE FROM notification_deliveries"); err != nil {
		t.Fatal(err)
	}
	var failures int32 = 1
	var got int32
	var lastBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := new(bytes.Buffer)
		_, _ = body.ReadFrom(r.Body)
		lastBody = body.Bytes()
		if atomic.AddInt32(&failures, -1) >= 0 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		atomic.AddInt32(&got, 1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	store := &notify.Store{DB: s.Ops, Now: func() time.Time { return base }}
	if _, err := store.UpsertRoute(ctx, notify.Route{ScopeType: "global", Channel: "webhook", Target: srv.URL, Enabled: true, EventKinds: []string{"task.submit"}}); err != nil {
		t.Fatal(err)
	}
	mustTask(t, s, "n1")
	mustTransition(t, s, "n1", task.ActionStart, task.TransitionOpts{})
	mustTransition(t, s, "n1", task.ActionSubmit, task.TransitionOpts{SubmissionID: "sub-n1"})
	now := base
	pub := newNotifyPublisher(s, &now, map[string]notify.Channel{"webhook": &notify.WebhookChannel{}})
	st, err := pub.PublishOnce(ctx)
	if err != nil || st.Dispatched != 1 || st.Retried != 1 {
		t.Fatalf("pass1 = %+v %v", st, err)
	}
	var outboxStatus string
	if err := s.DB.QueryRowContext(ctx, "SELECT status FROM task_outbox WHERE event_kind = 'task.submit'").Scan(&outboxStatus); err != nil || outboxStatus != "dispatched" {
		t.Fatalf("outbox = %q %v", outboxStatus, err)
	}
	// The delivered signal uses the deterministic id_rule v1.2 event id.
	var eventID string
	if err := s.Ops.QueryRowContext(ctx, "SELECT event_id FROM notification_deliveries WHERE event_kind = 'task.submit' LIMIT 1").Scan(&eventID); err != nil {
		t.Fatalf("delivery event id: %v", err)
	}
	if len(eventID) != 19 || eventID[:3] != "ev_" {
		t.Fatalf("event id = %q, want ev_ + 16 hex", eventID)
	}
	now = base.Add(3 * time.Second)
	if st, err = pub.PublishOnce(ctx); err != nil || st.Sent != 1 {
		t.Fatalf("pass2 = %+v %v", st, err)
	}
	if atomic.LoadInt32(&got) != 1 {
		t.Fatalf("webhook deliveries = %d", got)
	}
	var msg map[string]any
	if err := json.Unmarshal(lastBody, &msg); err != nil {
		t.Fatalf("message json: %v", err)
	}
	sig, _ := msg["signal"].(map[string]any)
	if sig["type"] != "SIG-COMPLETE" || msg["event_kind"] != "task.submit" {
		t.Fatalf("message = %s", lastBody)
	}
	var attempts int
	if err := s.Ops.QueryRowContext(ctx, "SELECT status, attempts FROM notification_deliveries WHERE event_kind = 'task.submit'").Scan(&outboxStatus, &attempts); err != nil {
		t.Fatal(err)
	}
	if outboxStatus != "sent" || attempts != 2 {
		t.Fatalf("delivery = %s/%d", outboxStatus, attempts)
	}
}

func TestNotifyQueueFallbackAndAck(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return base }
	if _, err := s.Ops.ExecContext(ctx, "DELETE FROM runtime_leases WHERE scope = ?", lease.ScopeTaskForgeWrite); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ops.ExecContext(ctx, "DELETE FROM notification_routes"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ops.ExecContext(ctx, "DELETE FROM notification_deliveries"); err != nil {
		t.Fatal(err)
	}
	mustTask(t, s, "n2")
	if _, err := s.RequestApproval(ctx, "task", "n2", "restore", task.Actor{Type: "human", ID: "h1"}, "needs approval"); err != nil {
		t.Fatal(err)
	}
	now := base
	pub := newNotifyPublisher(s, &now, nil)
	if st, err := pub.PublishOnce(ctx); err != nil || st.Dispatched != 1 {
		t.Fatalf("dispatched = %+v %v", st, err)
	}
	store := &notify.Store{DB: s.Ops, Now: func() time.Time { return now }}
	list, err := store.ListDeliveries(ctx, "queued", 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("queued = %d %v", len(list), err)
	}
	if list[0].SignalType != "SIG-ATTENTION" || list[0].SourceEvent != "attention_raised" {
		t.Fatalf("approval delivery = %+v", list[0])
	}
	if err := store.AckDelivery(ctx, list[0].DeliveryID, "sent"); err != nil {
		t.Fatalf("ack: %v", err)
	}
	d, _ := store.ListDeliveries(ctx, "sent", 10)
	if len(d) != 1 {
		t.Fatalf("acked deliveries = %d", len(d))
	}
}

func TestNotifyAdminAPI(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	if _, err := s.Ops.ExecContext(ctx, "DELETE FROM notification_routes"); err != nil {
		t.Fatal(err)
	}
	h := &notify.Handler{Store: &notify.Store{DB: s.Ops}}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/internal/v1/notifications/routes", `{"scope_type":"global","channel":"webhook","target":"http://example.invalid/hook","event_kinds":["task.submit"],"enabled":true}`, nil)
	if code != http.StatusOK || body["route_id"] == "" {
		t.Fatalf("upsert route = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/internal/v1/notifications/routes", "", nil)
	if code != http.StatusOK {
		t.Fatalf("list routes = %d", code)
	}
	if routes, _ := body["routes"].([]any); len(routes) != 1 {
		t.Fatalf("routes = %v", body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/internal/v1/notifications/deliveries?status=sent", "", nil)
	if code != http.StatusOK {
		t.Fatalf("list deliveries = %d", code)
	}
	_ = body
}
