//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestLegacyTaskImport(t *testing.T) {
	ctx := context.Background()
	s, work := newTaskStore(t)
	uid := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	actor := task.Actor{Type: "system", ID: task.NewID()}

	rep, err := s.ImportProjectTasks(ctx, uid, legacyMap(t, legacyProjectJSON), actor)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if rep.Tasks != 3 || rep.Inserted != 3 || rep.Existing != 0 || rep.Dependencies != 2 || rep.Skipped != 1 {
		t.Fatalf("report = %+v", rep)
	}

	for id, want := range map[string]string{"w1": "planned", "w2": "assigned", "w3": "submitted"} {
		var status string
		if err := work.QueryRowContext(ctx, "SELECT status FROM tasks WHERE id = ?", id).Scan(&status); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		if status != want {
			t.Fatalf("%s status = %q, want %q", id, status, want)
		}
	}
	var importedEvents int
	if err := work.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_events WHERE source = 'imported' AND project_uid = ?", uid).Scan(&importedEvents); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if importedEvents != 3 {
		t.Fatalf("imported events = %d", importedEvents)
	}
	var deps int
	if err := work.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_dependencies WHERE task_id IN ('w2','w3')").Scan(&deps); err != nil {
		t.Fatalf("count deps: %v", err)
	}
	if deps != 2 {
		t.Fatalf("deps = %d", deps)
	}

	// re-import: insert-only, no duplicates, unchanged rows report existing
	rep2, err := s.ImportProjectTasks(ctx, uid, legacyMap(t, legacyProjectJSON), actor)
	if err != nil {
		t.Fatalf("reimport: %v", err)
	}
	if rep2.Inserted != 0 || rep2.Existing != 3 || rep2.StatusMismatch != 0 || rep2.Dependencies != 2 {
		t.Fatalf("reimport report = %+v", rep2)
	}

	// a changed legacy status is reported, not overwritten
	changed := legacyMap(t, legacyProjectJSON)
	t1 := changed["tasks"].([]any)[0].(map[string]any)
	t1["status"] = "completed"
	rep3, err := s.ImportProjectTasks(ctx, uid, changed, actor)
	if err != nil {
		t.Fatalf("changed import: %v", err)
	}
	if rep3.StatusMismatch != 1 {
		t.Fatalf("mismatch report = %+v", rep3)
	}
	var status string
	if err := work.QueryRowContext(ctx, "SELECT status FROM tasks WHERE id = 'w1'").Scan(&status); err != nil {
		t.Fatalf("read w1: %v", err)
	}
	if status != "planned" {
		t.Fatalf("w1 overwritten to %q", status)
	}
}
