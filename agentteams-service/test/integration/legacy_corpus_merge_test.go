//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// TestLegacyCorpusMerge is the task/v1 design acceptance run: the real corpus
// is grouped (global + team copies of one entity), merged with the documented
// precedence rules, then imported once per entity. It fails when the merged
// entity/task counts drift from the inventory or when an import fails.
func TestLegacyCorpusMerge(t *testing.T) {
	root := os.Getenv("AGENTTEAMS_LEGACY_CORPUS")
	if root == "" {
		t.Skip("AGENTTEAMS_LEGACY_CORPUS not set")
	}
	ctx := context.Background()
	s, _ := newTaskStore(t)
	actor := task.Actor{Type: "system", ID: "importer"}
	rep, images, err := task.LoadLegacyCorpus(root)
	if err != nil {
		t.Fatalf("load corpus: %v", err)
	}
	t.Logf("corpus: files=%d invalid_json=%d project_images=%d duplicated_projects=%d task_images=%d duplicated_tasks=%d missing_project_meta=%d missing_task_meta=%d",
		rep.Files, len(rep.InvalidJSON), rep.ProjectImages, rep.DuplicatedProjects, rep.TaskImages, rep.DuplicatedTasks, len(rep.MissingProjectMeta), len(rep.MissingTaskMeta))
	if rep.Files != 164 || len(rep.InvalidJSON) != 2 {
		t.Fatalf("inventory drift: files=%d invalid=%v", rep.Files, rep.InvalidJSON)
	}
	// 43 = 41 main project entities (52 valid metas - 11 dual-meta duplicate
	// pairs) + 2 cross-project-only entities; the 3 cross-project dirs
	// (task/v1 design) fold into these (one shares its id with a main project).
	// +3 global stub projects for orphan tasks (task/v1 design: stubs for the
	// two missing project images "daily-luo" / "sle-toolchain-survey-...",
	// plus one shared stub for the 7 project-less task-only images) = 46.
	// 94 = 102 real task metas - 8 dual-meta duplicate pairs; the other 7 of
	// task/v1 design's 15 directory-level duplicate task ids have no global meta and
	// are therefore not entities.
	if rep.ProjectImages != 46 || rep.TaskImages != 94 {
		t.Fatalf("entity drift: projects=%d tasks=%d (expected 46/94)", rep.ProjectImages, rep.TaskImages)
	}
	t.Logf("orphan stub projects: %d", rep.OrphanStubProjects)
	// §5.3 explicit status table must be applied.
	statusOf := map[string]any{}
	for _, img := range images {
		statusOf[img.ProjectID] = img.Merged["status"]
	}
	for _, tc := range []struct{ id, want string }{
		{"node1-cpu-temp-monitor-20260630-133526", "completed"},
		{"report-revision-20260615-142136", "completed"},
		{"weekly-analysis-20260616-073701", "completed"},
		{"tech-proposal-revision-20260615-180841", "active"},
	} {
		if statusOf[tc.id] != tc.want {
			t.Errorf("status override %s = %v, want %s", tc.id, statusOf[tc.id], tc.want)
		}
	}
	type result struct {
		ProjectID string   `json:"project_id"`
		OK        bool     `json:"ok"`
		Error     string   `json:"error,omitempty"`
		Inserted  int      `json:"inserted"`
		Tasks     int      `json:"tasks"`
		Codes     []string `json:"validation_codes,omitempty"`
	}
	var results []result
	imported, failed, importedTasks := 0, 0, 0
	for _, img := range images {
		uid := task.NewID()
		report, err := s.ImportLegacyProject(ctx, task.LegacyImportRequest{Path: img.ProjectID, ProjectUID: uid, Meta: img.Merged}, actor)
		if err != nil {
			results = append(results, result{ProjectID: img.ProjectID, Error: err.Error()})
			t.Logf("merged import %s: %v", img.ProjectID, err)
			failed++
			continue
		}
		imported++
		res := result{ProjectID: img.ProjectID, OK: true}
		if report.Tasks != nil {
			res.Inserted = report.Tasks.Inserted
			res.Tasks = report.Tasks.Tasks
			importedTasks += report.Tasks.Inserted
		}
		if report.Validation != nil {
			for _, ve := range report.Validation.Errors {
				res.Codes = append(res.Codes, ve.Code)
			}
		}
		results = append(results, res)
	}
	t.Logf("merged import: %d/%d projects, %d tasks inserted, %d failed", imported, len(images), importedTasks, failed)
	if failed != 0 {
		t.Fatalf("merged import failures = %d", failed)
	}
	if importedTasks < rep.TaskImages {
		t.Fatalf("task coverage = %d inserted for %d task entities", importedTasks, rep.TaskImages)
	}
	if out := os.Getenv("AGENTTEAMS_LEGACY_MERGE_REPORT"); out != "" {
		data, err := json.MarshalIndent(map[string]any{"discovery": rep, "imported": imported, "failed": failed, "tasks": importedTasks, "results": results}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(out, data, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("merge report written to %s", out)
	}
}
