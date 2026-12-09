//go:build integration

package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/notify"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestNotifyRedispatchSameEventIDDedupes(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return base }
	if _, err := s.Ops.ExecContext(ctx, "DELETE FROM runtime_leases WHERE scope = 'taskforge:write'"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"DELETE FROM notification_routes", "DELETE FROM notification_deliveries"} {
		if _, err := s.Ops.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(srv.Close)
	store := &notify.Store{DB: s.Ops, Now: func() time.Time { return base }}
	if _, err := store.UpsertRoute(ctx, notify.Route{ScopeType: "global", Channel: "webhook", Target: srv.URL, Enabled: true, EventKinds: []string{"task.submit"}}); err != nil {
		t.Fatal(err)
	}
	mustTask(t, s, "dedupe1")
	mustTransition(t, s, "dedupe1", task.ActionStart, task.TransitionOpts{})
	mustTransition(t, s, "dedupe1", task.ActionSubmit, task.TransitionOpts{SubmissionID: "sub-dedupe1"})
	now := base
	pub := newNotifyPublisher(s, &now, map[string]notify.Channel{"webhook": &notify.WebhookChannel{}})
	if st, err := pub.PublishOnce(ctx); err != nil || st.Dispatched != 1 {
		t.Fatalf("pass1 = %+v %v", st, err)
	}
	// Simulate a crash after deliveries were inserted but before the outbox
	// row was marked dispatched: the retry must reuse the same event id.
	if _, err := s.DB.ExecContext(ctx, "UPDATE task_outbox SET status = 'pending', dispatched_at = NULL WHERE event_kind = 'task.submit'"); err != nil {
		t.Fatal(err)
	}
	if st, err := pub.PublishOnce(ctx); err != nil || st.Dispatched != 1 {
		t.Fatalf("pass2 = %+v %v", st, err)
	}
	var deliveries int
	var ids int
	if err := s.Ops.QueryRowContext(ctx, "SELECT COUNT(*), COUNT(DISTINCT event_id) FROM notification_deliveries WHERE event_kind = 'task.submit'").Scan(&deliveries, &ids); err != nil {
		t.Fatal(err)
	}
	if deliveries != 1 || ids != 1 {
		t.Fatalf("deliveries = %d distinct ids = %d, want 1/1", deliveries, ids)
	}
}
