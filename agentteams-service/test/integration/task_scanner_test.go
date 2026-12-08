//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/lease"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestT6ScannerWakes(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	now := base
	s.Now = func() time.Time { return now }
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	const team = "01ARZ3NDEKTSV4RRFFQ69G5FAA"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "t6", Name: "T6", OwnerScope: "team", OwnerTeamID: team}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatalf("project: %v", err)
	}
	actor := task.Actor{Type: "human", ID: "h1"}
	for _, id := range []string{"d1", "x1", "l1", "s1"} {
		if _, err := s.Create(ctx, &task.Task{ID: id, ProjectUID: project, Title: id}, actor); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	old := base.Add(-2 * time.Hour)
	if _, err := s.DB.ExecContext(ctx, "UPDATE tasks SET needs_reconcile = 1 WHERE id = ?", "x1"); err != nil {
		t.Fatalf("divergence: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, "UPDATE tasks SET status = ?, lease_until = ? WHERE id = ?", "in_progress", old, "l1"); err != nil {
		t.Fatalf("lease: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, "UPDATE tasks SET status = ?, updated_at = ? WHERE id = ?", "submitted", old, "s1"); err != nil {
		t.Fatalf("submitted: %v", err)
	}
	l, err := s.CreateLoop(ctx, &task.Loop{TeamUID: team, ProjectUID: project, Name: "t6-loop", Trigger: []byte("{\"kind\":\"manual\"}"), MaxIterations: 3, MinIntervalSec: 60}, actor)
	if err != nil {
		t.Fatalf("loop: %v", err)
	}
	occ, _, err := s.CreateOccurrence(ctx, l.ID, "manual", old, old, "pending", old)
	if err != nil {
		t.Fatalf("occurrence: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, "UPDATE loop_occurrences SET updated_at = ? WHERE id = ?", old, occ.ID); err != nil {
		t.Fatalf("occurrence age: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO loop_iterations (id, loop_id, occurrence_id, n, status, created_at, updated_at) VALUES (?, ?, ?, 1, ?, ?, ?)", "it-stuck", l.ID, occ.ID, "executing", old, old); err != nil {
		t.Fatalf("iteration: %v", err)
	}
	ops := openOpsForScheduler(t)
	// Scanner wakes are deduped for 24h in ops.idempotency_keys; a rerun on a
	// shared test DB must start from a clean wake window.
	if _, err := ops.ExecContext(ctx, "DELETE FROM idempotency_keys WHERE idem_key LIKE 'scanner:%'"); err != nil {
		t.Fatalf("clear scanner idem: %v", err)
	}
	ls := &lease.Store{DB: ops, Now: func() time.Time { return now }}
	sc := task.NewScanner(s, ls)
	sc.Clock = func() time.Time { return now }
	sc.Holder = "scanner-t6"
	stats, err := sc.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if stats.Wakes < 5 {
		t.Fatalf("wakes = %d (%+v), want >= 5", stats.Wakes, stats)
	}
	if stats.Occurrences != 1 {
		t.Fatalf("occurrences = %d", stats.Occurrences)
	}
	got, err := s.GetOccurrence(ctx, occ.ID)
	if err != nil || got.Status != "wait_human" {
		t.Fatalf("occurrence = %v %v", got, err)
	}
	var kinds int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(DISTINCT event_kind) FROM task_outbox WHERE project_uid = ?", project).Scan(&kinds); err != nil {
		t.Fatalf("outbox kinds: %v", err)
	}
	if kinds < 5 {
		t.Fatalf("outbox kinds = %d", kinds)
	}
	if stats2, err := sc.ScanOnce(ctx); err != nil || stats2.Wakes != 0 {
		t.Fatalf("second scan = %+v %v", stats2, err)
	}
	sc2 := task.NewScanner(s, ls)
	sc2.Clock = func() time.Time { return now }
	sc2.Holder = "scanner-t6-b"
	if stats3, err := sc2.ScanOnce(ctx); err != nil || stats3.LeaseAcquired {
		t.Fatalf("second writer = %+v %v", stats3, err)
	}
}
