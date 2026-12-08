//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/lease"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestScannerFragmentation(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return base }
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "frag", Name: "Frag", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatal(err)
	}
	actor := task.Actor{Type: "human", ID: "h1"}
	meta := func(goal string) string {
		raw, _ := json.Marshal(map[string]any{"goal_ref": goal, "complexity": "simple"})
		return string(raw)
	}
	add := func(id, goal string) {
		if _, err := s.Create(ctx, &task.Task{ID: id, ProjectUID: project, Title: id}, actor); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		if _, err := s.DB.ExecContext(ctx, "UPDATE tasks SET metadata_json = ? WHERE id = ?", meta(goal), id); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"f1", "f2", "f3", "f4"} {
		add(id, "g1")
	}
	for _, id := range []string{"f5", "f6", "f7"} {
		add(id, "g2")
	}
	add("f8", "g3")
	ops := openOpsForScheduler(t)
	if _, err := ops.ExecContext(ctx, "DELETE FROM idempotency_keys WHERE idem_key LIKE 'scanner:%'"); err != nil {
		t.Fatalf("clear fragmentation idem: %v", err)
	}
	ls := &lease.Store{DB: ops, Now: func() time.Time { return base }}
	sc := task.NewScanner(s, ls)
	sc.Clock = func() time.Time { return base }
	sc.Holder = "scanner-frag"
	stats, err := sc.ScanOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Fragmentation != 1 {
		t.Fatalf("fragmentation = %d (%+v)", stats.Fragmentation, stats)
	}
	var payload string
	if err := s.DB.QueryRowContext(ctx, "SELECT payload_json FROM task_outbox WHERE event_kind = 'suspected_loop_fragmentation'").Scan(&payload); err != nil {
		t.Fatalf("outbox: %v", err)
	}
	if !json.Valid([]byte(payload)) {
		t.Fatalf("payload = %s", payload)
	}
	stats, err = sc.ScanOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Fragmentation != 0 {
		t.Fatalf("second scan fragmentation = %d", stats.Fragmentation)
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_outbox WHERE event_kind = 'suspected_loop_fragmentation'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("fragmentation outbox rows = %d", n)
	}
}
