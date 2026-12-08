//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/lease"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func seedCheckpoint(t *testing.T, s *task.Store, taskID string, seq int, kind string, pinned bool, created, expires time.Time) {
	t.Helper()
	var exp any
	if !expires.IsZero() {
		exp = expires
	}
	if _, err := s.DB.ExecContext(context.Background(), "INSERT INTO task_checkpoints (checkpoint_id, task_id, seq, kind, state_json, state_hash, pinned, expires_at, created_at) VALUES (?, ?, ?, ?, JSON_OBJECT(), ?, ?, ?, ?)",
		fmt.Sprintf("cp-%s-%d", taskID, seq), taskID, seq, kind, fmt.Sprintf("h%d", seq), pinned, exp, created); err != nil {
		t.Fatalf("seed checkpoint: %v", err)
	}
}

func TestCheckpointRetentionGC(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return base }
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "gc", Name: "GC", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, &task.Task{ID: "g1", ProjectUID: project, Title: "G1"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 25; i++ {
		seedCheckpoint(t, s, "g1", i, "auto", false, base.Add(-time.Duration(25-i)*time.Minute), time.Time{})
	}
	seedCheckpoint(t, s, "g1", 100, "auto", true, base.Add(-200*24*time.Hour), time.Time{})
	seedCheckpoint(t, s, "g1", 101, "manual", false, base.Add(-200*24*time.Hour), time.Time{})
	n, err := s.PruneCheckpoints(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Fatalf("deleted = %d, want 5", n)
	}
	var autos, pinned, manual int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_checkpoints WHERE task_id = 'g1' AND kind = 'auto' AND pinned = 0").Scan(&autos); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_checkpoints WHERE task_id = 'g1' AND pinned = 1").Scan(&pinned); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_checkpoints WHERE task_id = 'g1' AND kind = 'manual'").Scan(&manual); err != nil {
		t.Fatal(err)
	}
	if autos != 20 || pinned != 1 || manual != 1 {
		t.Fatalf("autos=%d pinned=%d manual=%d", autos, pinned, manual)
	}
	// adding one more auto pushes the oldest kept one out (cap) and the
	// explicitly expired one is removed too: 2 deletions.
	seedCheckpoint(t, s, "g1", 200, "auto", false, base.Add(-time.Minute), base.Add(-time.Hour))
	if n, err = s.PruneCheckpoints(ctx, base); err != nil || n != 2 {
		t.Fatalf("expiry prune = %d, %v", n, err)
	}
}

func TestScannerPrunesCheckpoints(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return base }
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "gcs", Name: "GCS", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, &task.Task{ID: "gs1", ProjectUID: project, Title: "GS1"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 25; i++ {
		seedCheckpoint(t, s, "gs1", i, "auto", false, base.Add(-time.Duration(25-i)*time.Minute), time.Time{})
	}
	ops := openOpsForScheduler(t)
	if _, err := ops.ExecContext(ctx, "DELETE FROM idempotency_keys WHERE idem_key LIKE 'scanner:%'"); err != nil {
		t.Fatal(err)
	}
	ls := &lease.Store{DB: ops, Now: func() time.Time { return base }}
	sc := task.NewScanner(s, ls)
	sc.Clock = func() time.Time { return base }
	sc.Holder = "scanner-gc"
	stats, err := sc.ScanOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.CheckpointsPruned != 5 {
		t.Fatalf("pruned = %d (%+v)", stats.CheckpointsPruned, stats)
	}
}
