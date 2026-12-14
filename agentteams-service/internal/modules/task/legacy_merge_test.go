package task

import "testing"

func TestMergeLegacyProjectPrecedence(t *testing.T) {
	img := &LegacyProjectImage{
		ProjectID: "weekly-analysis-20260616-073701",
		Files: []CorpusFile{
			{Rel: "teams/sysdev-team/shared/projects/p/meta.json", Kind: CorpProjectTeam, Team: "sysdev-team",
				Meta: map[string]any{"project_id": "weekly-analysis-20260616-073701", "title": "Weekly", "status": "active", "source": "matrix", "requester": "u1", "created_at": "2026-06-16T08:00:00Z", "updated_at": "2026-06-16T09:00:00Z", "tasks": []any{map[string]any{"task_id": "t1", "title": "T1", "status": "submitted"}}}},
			{Rel: "shared/projects/p/meta.json", Kind: CorpProjectGlobal,
				Meta: map[string]any{"project_id": "weekly-analysis-20260616-073701", "status": "completed", "created_at": "2026-06-16T07:59:00Z", "updated_at": "2026-06-16T09:30:00Z", "completed_at": "2026-06-16T09:30:00Z", "project_room_id": "!r:matrix.local", "workers": []any{"w1"}, "executor": "bot", "requester": "global-u"}},
		},
	}
	merged, conflicts := mergeLegacyProject(img)
	if merged["status"] != "completed" {
		t.Fatalf("explicit §5.3 status must win, got %v", merged["status"])
	}
	if len(conflicts) != 1 {
		t.Fatalf("conflicts = %v", conflicts)
	}
	if merged["created_at"] != "2026-06-16T07:59:00Z" {
		t.Fatalf("created_at must be earliest, got %v", merged["created_at"])
	}
	if merged["updated_at"] != "2026-06-16T09:30:00Z" || merged["completed_at"] != "2026-06-16T09:30:00Z" {
		t.Fatalf("updated/completed must be latest, got %v/%v", merged["updated_at"], merged["completed_at"])
	}
	if merged["source"] != "matrix" || merged["requester"] != "u1" {
		t.Fatalf("team fields must win: %v/%v", merged["source"], merged["requester"])
	}
	if merged["project_room_id"] != "!r:matrix.local" || merged["executor"] != "bot" {
		t.Fatalf("global-only fields must be filled: %v/%v", merged["project_room_id"], merged["executor"])
	}
	src, _ := merged["legacy_sources"].([]any)
	if len(src) != 2 {
		t.Fatalf("legacy_sources = %v", merged["legacy_sources"])
	}
}

func TestMergeLegacyTaskPrecedence(t *testing.T) {
	task := &corpusTask{TaskID: "t1", ProjectID: "p1", Sources: []CorpusFile{
		{Rel: "teams/x/shared/tasks/t1/meta.json", Kind: CorpTaskTeam,
			Meta: map[string]any{"task_id": "t1", "task_title": "Team title", "status": "submitted", "assigned_at": "2026-06-16T08:10:00Z", "acknowledged_at": "2026-06-16T08:20:00Z", "submitted_at": "2026-06-16T09:00:00Z", "assigned_to": "harmony-dev"}},
		{Rel: "shared/tasks/t1/meta.json", Kind: CorpTaskGlobal,
			Meta: map[string]any{"task_id": "t1", "title": "Global title", "status": "assigned", "assigned_to": "sys-dev", "executor": "bot", "submitted_at": "2026-06-16T09:30:00Z"}},
	}}
	merged := mergeLegacyTask(task)
	if merged["assigned_to"] != "harmony-dev" {
		t.Fatalf("team assignee must win, got %v", merged["assigned_to"])
	}
	if merged["executor"] != "bot" {
		t.Fatalf("global executor must fill, got %v", merged["executor"])
	}
	if merged["submitted_at"] != "2026-06-16T09:30:00Z" {
		t.Fatalf("submitted_at must be the latest, got %v", merged["submitted_at"])
	}
	if merged["assigned_at"] != "2026-06-16T08:10:00Z" || merged["acknowledged_at"] != "2026-06-16T08:20:00Z" {
		t.Fatalf("assigned/acknowledged must be earliest: %v/%v", merged["assigned_at"], merged["acknowledged_at"])
	}
}
