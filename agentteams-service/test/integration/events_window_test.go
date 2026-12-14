//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// TestEventFeedUTCTimeWindow pins D.3: before/after are unix seconds over the
// UTC wall clock in created_at, independent of the DB session time zone. On
// seekdb the session zone is +08:00, so the pre-fix FROM_UNIXTIME comparison
// returned no rows for a window that actually contains the events.
func TestEventFeedUTCTimeWindow(t *testing.T) {
	s, wdb := newTaskStore(t)
	ctx := context.Background()
	const proj = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	at := func(h, m, sec int) time.Time { return time.Date(2026, 11, 16, h, m, sec, 0, time.UTC) }
	seeds := []struct {
		id string
		at time.Time
	}{
		{"evt-window-1", at(4, 0, 0)},
		{"evt-window-2", at(4, 30, 0)},
		{"evt-window-3", at(4, 59, 59)},
		{"evt-window-4", at(5, 0, 0)},
	}
	for i, s := range seeds {
		if _, err := wdb.ExecContext(ctx, `INSERT INTO task_events (event_id, seq, task_id, project_uid, kind, to_status, created_at) VALUES (?, ?, ?, ?, 'task.created', 'planned', ?)`,
			s.id, 1000+i, "task-window", proj, s.at); err != nil {
			t.Fatalf("seed %s: %v", s.id, err)
		}
	}
	t.Cleanup(func() {
		_, _ = wdb.ExecContext(context.Background(), "DELETE FROM task_events WHERE event_id LIKE 'evt-window-%'")
	})

	unix := func(tm time.Time) int64 { return tm.Unix() }
	cases := []struct {
		name   string
		after  int64
		before int64
		want   int
	}{
		{"bounded window [04:00,05:00]", unix(at(4, 0, 0)), unix(at(5, 0, 0)), 4},
		{"inner window [04:00,04:59:59]", unix(at(4, 0, 0)), unix(at(4, 59, 59)), 3},
		{"after only", unix(at(4, 0, 0)), 0, 4},
		{"before only", 0, unix(at(5, 0, 0)), 4},
		{"single instant 04:30", unix(at(4, 30, 0)), unix(at(4, 30, 0)), 1},
		{"empty window [06:00,07:00]", unix(at(6, 0, 0)), unix(at(7, 0, 0)), 0},
		{"unbounded", 0, 0, 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.EventFeed(ctx, proj, "task-window", tc.before, tc.after, 50)
			if err != nil {
				t.Fatalf("EventFeed: %v", err)
			}
			if len(got) != tc.want {
				t.Fatalf("events = %d, want %d (%s)", len(got), tc.want, fmt.Sprint(tc))
			}
		})
	}
}
