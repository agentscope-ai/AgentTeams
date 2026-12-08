//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestLegacyImportConflictLog(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	var meta1 map[string]any
	if err := json.Unmarshal([]byte(`{"project_id":"p1","title":"P1","tasks":[{"task_id":"t1","title":"T1","status":"pending"}]}`), &meta1); err != nil {
		t.Fatal(err)
	}
	req := task.LegacyImportRequest{Path: "shared/projects/p1/meta.json", DirName: "p1", ProjectUID: project, Meta: meta1}
	rep, err := s.ImportLegacyProject(ctx, req, task.Actor{Type: "system", ID: "importer"})
	if err != nil {
		t.Fatalf("first import: %v", err)
	}
	if rep.Reconciliation == nil || !rep.Reconciliation.OK {
		t.Fatalf("reconciliation = %+v", rep.Reconciliation)
	}
	if _, err := s.Transition(ctx, "t1", task.ActionStart, task.Actor{Type: "system", ID: "admin"}, task.TransitionOpts{}); err != nil {
		t.Fatalf("transition: %v", err)
	}
	var meta2 map[string]any
	if err := json.Unmarshal([]byte(`{"project_id":"p1","title":"P1","tasks":[{"task_id":"t1","title":"T1","status":"completed"}]}`), &meta2); err != nil {
		t.Fatal(err)
	}
	req2 := task.LegacyImportRequest{Path: "shared/projects/p1/retry-meta.json", ProjectUID: project, Meta: meta2}
	rep2, err := s.ImportLegacyProject(ctx, req2, task.Actor{Type: "system", ID: "importer"})
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if rep2.Conflicts != 1 || rep2.Tasks == nil || rep2.Tasks.StatusMismatch != 1 {
		t.Fatalf("conflicts=%d report=%+v", rep2.Conflicts, rep2.Tasks)
	}
	var legacy, live, resolution string
	if err := s.DB.QueryRowContext(ctx, "SELECT COALESCE(legacy_value,''), COALESCE(live_value,''), resolution FROM import_conflicts WHERE batch_id = ? AND entity_id = 't1' AND field = 'status'", rep2.BatchID).Scan(&legacy, &live, &resolution); err != nil {
		t.Fatalf("conflict row: %v", err)
	}
	if legacy != "completed" || live != "in_progress" || resolution != "kept_live" {
		t.Fatalf("conflict = %s/%s/%s", legacy, live, resolution)
	}
	var status string
	if err := s.DB.QueryRowContext(ctx, "SELECT status FROM tasks WHERE id = 't1'").Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "in_progress" {
		t.Fatalf("live status overwritten: %s", status)
	}
	// the same entity+field is deduped on rerun
	if _, err := s.ImportLegacyProject(ctx, task.LegacyImportRequest{Path: "shared/projects/p1/retry-meta-2.json", ProjectUID: project, Meta: meta2}, task.Actor{Type: "system", ID: "importer"}); err != nil {
		t.Fatalf("third import: %v", err)
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM import_conflicts WHERE entity_id = 't1' AND field = 'status'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("conflict rows = %d", n)
	}
}
