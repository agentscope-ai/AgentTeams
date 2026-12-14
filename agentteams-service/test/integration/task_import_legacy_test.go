//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

const legacyMetaJSON = `{"project_id":"p1","title":"P1","status":"active","room_id":"!room:matrix.local","tasks":[{"task_id":"t1","title":"T1","status":"pending","depends_on":[],"created_at":"2026-11-01T10:00:00Z"},{"task_id":"t2","title":"T2","status":"in_progress","depends_on":["t1"],"created_at":"2026-11-01T11:00:00Z"}]}`

func TestLegacyImportDryRunAndRollback(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	var meta map[string]any
	if err := json.Unmarshal([]byte(legacyMetaJSON), &meta); err != nil {
		t.Fatal(err)
	}
	req := task.LegacyImportRequest{Source: "legacy-meta", Scope: "global", Path: "shared/projects/p1/meta.json", DirName: "p1", ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Meta: meta}
	req.DryRun = true
	dry, err := s.ImportLegacyProject(ctx, req, task.Actor{Type: "system", ID: "importer"})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if dry.Validation == nil || len(dry.Validation.Errors) != 0 {
		t.Fatalf("validation = %+v", dry.Validation)
	}
	var batches, tasks int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM import_batches").Scan(&batches); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks").Scan(&tasks); err != nil {
		t.Fatal(err)
	}
	if batches != 0 || tasks != 0 {
		t.Fatalf("dry run wrote rows: batches=%d tasks=%d", batches, tasks)
	}
	req.DryRun = false
	rep, err := s.ImportLegacyProject(ctx, req, task.Actor{Type: "system", ID: "importer"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if rep.BatchID == "" || rep.Reused || rep.Tasks == nil || rep.Tasks.Inserted != 2 {
		t.Fatalf("report = %+v", rep)
	}
	b, err := s.GetImportBatch(ctx, rep.BatchID)
	if err != nil || b.Status != "completed" {
		t.Fatalf("batch = %+v %v", b, err)
	}
	// same source/path/sha rerun is a no-op reusing the batch
	rep2, err := s.ImportLegacyProject(ctx, req, task.Actor{Type: "system", ID: "importer"})
	if err != nil || !rep2.Reused || rep2.BatchID != rep.BatchID {
		t.Fatalf("rerun = %+v %v", rep2, err)
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks").Scan(&tasks); err != nil {
		t.Fatal(err)
	}
	if tasks != 2 {
		t.Fatalf("tasks = %d", tasks)
	}
	if err := s.RollbackImportBatch(ctx, rep.BatchID, task.Actor{Type: "system", ID: "importer"}); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks").Scan(&tasks); err != nil {
		t.Fatal(err)
	}
	if tasks != 0 {
		t.Fatalf("tasks after rollback = %d", tasks)
	}
	if b, _ := s.GetImportBatch(ctx, rep.BatchID); b.Status != "rolled_back" {
		t.Fatalf("batch status = %q", b.Status)
	}
}

// TestLegacyImportIdempotentWithoutPath pins the D.6 regression: rerunning a
// pathless import (path stored as NULL) must reuse the completed batch instead
// of creating a second one.
func TestLegacyImportIdempotentWithoutPath(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	var meta map[string]any
	if err := json.Unmarshal([]byte(legacyMetaJSON), &meta); err != nil {
		t.Fatal(err)
	}
	req := task.LegacyImportRequest{Source: "legacy-meta-nopath", Scope: "global", Path: "", DirName: "p1", ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Meta: meta}
	rep, err := s.ImportLegacyProject(ctx, req, task.Actor{Type: "system", ID: "importer"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if rep.Reused || rep.BatchID == "" {
		t.Fatalf("first import reused = %+v", rep)
	}
	var batches, tasks int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM import_batches").Scan(&batches); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks").Scan(&tasks); err != nil {
		t.Fatal(err)
	}
	if batches != 1 || tasks != 2 {
		t.Fatalf("batches=%d tasks=%d", batches, tasks)
	}
	rep2, err := s.ImportLegacyProject(ctx, req, task.Actor{Type: "system", ID: "importer"})
	if err != nil {
		t.Fatalf("reimport: %v", err)
	}
	if !rep2.Reused || rep2.BatchID != rep.BatchID {
		t.Fatalf("pathless rerun did not reuse batch: first=%s second=%s reused=%v", rep.BatchID, rep2.BatchID, rep2.Reused)
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM import_batches").Scan(&batches); err != nil {
		t.Fatal(err)
	}
	if batches != 1 {
		t.Fatalf("duplicate batch rows = %d", batches)
	}
}

func TestLegacyImportValidation(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	meta := map[string]any{
		"project_id": "bad",
		"room_id":    "not-a-room",
		"tasks": []any{
			map[string]any{"task_id": "x1", "title": "X1", "status": "weird", "depends_on": []any{"x1"}},
		},
	}
	rep, err := s.ImportLegacyProject(ctx, task.LegacyImportRequest{
		Path: "shared/projects/bad/meta.json", DirName: "different", ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Meta: meta, DryRun: true,
	}, task.Actor{Type: "system", ID: "importer"})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	codes := map[string]bool{}
	for _, e := range rep.Validation.Errors {
		codes[e.Code] = true
	}
	for _, want := range []string{"V2", "V4", "V5", "V6"} {
		if !codes[want] {
			t.Fatalf("missing %s in %+v", want, rep.Validation.Errors)
		}
	}
	if len(rep.Validation.Quarantined) != 1 || rep.Validation.Quarantined[0] != "x1" {
		t.Fatalf("quarantined = %v", rep.Validation.Quarantined)
	}
}

func TestLegacyImportHTTP(t *testing.T) {
	ts, _ := newTaskHTTP(t)
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/imports/legacy", `{"path":"shared/projects/p1/meta.json","dir_name":"p1","project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","dry_run":true,"meta":`+legacyMetaJSON+`}`, nil)
	if code != http.StatusOK || body["dry_run"] != true {
		t.Fatalf("dry run = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/imports/legacy", `{"path":"shared/projects/p1/meta.json","dir_name":"p1","project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAV","meta":`+legacyMetaJSON+`}`, nil)
	if code != http.StatusOK {
		t.Fatalf("import = %d %v", code, body)
	}
	batchID, _ := body["batch_id"].(string)
	if batchID == "" {
		t.Fatalf("batch id = %v", body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/imports/"+batchID, "", nil)
	if code != http.StatusOK || body["status"] != "completed" {
		t.Fatalf("batch = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/imports/"+batchID+"/conflicts", "", nil)
	if code != http.StatusOK {
		t.Fatalf("conflicts = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/imports", "", nil)
	if code != http.StatusOK {
		t.Fatalf("list = %d", code)
	}
	if list, _ := body["batches"].([]any); len(list) != 1 {
		t.Fatalf("batches = %v", body["batches"])
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/imports/"+batchID+"/rollback", "", nil)
	if code != http.StatusOK {
		t.Fatalf("rollback = %d", code)
	}
}

// TestLegacyImportProjectRooms pins 13/28 §7.6: project_room_id becomes the
// primary project binding, task room_id becomes a role=task binding, and
// rollback removes the bindings created by the batch.
func TestLegacyImportProjectRooms(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	projectRoomID := "!project-room-" + suffix + ":matrix.local"
	taskRoomID := "!task-room-" + suffix + ":matrix.local"
	meta := map[string]any{
		"project_id":      "rooms-p1-" + suffix,
		"title":           "Rooms P1",
		"status":          "active",
		"project_room_id": "room:" + projectRoomID,
		"source_room_id":  "!source-room-" + suffix + ":matrix.local",
		"tasks": []any{
			map[string]any{"task_id": "rooms-t1-" + suffix, "title": "T1", "status": "done", "room_id": "matrix:" + taskRoomID},
		},
	}
	req := task.LegacyImportRequest{Source: "legacy-meta-rooms", Scope: "global", Path: "shared/projects/rooms-p1-" + suffix + "/meta.json", DirName: "rooms-p1-" + suffix, ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Meta: meta}
	rep, err := s.ImportLegacyProject(ctx, req, task.Actor{Type: "system", ID: "importer"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if rep.Rooms == nil || rep.Rooms.Bound != 2 || rep.Rooms.Conflicts != 0 {
		t.Fatalf("rooms = %+v", rep.Rooms)
	}
	var projectRole string
	var projectPrimary int
	if err := s.Res.QueryRowContext(ctx, "SELECT role, is_primary FROM project_rooms WHERE project_uid = ? AND room_id = ?", "01ARZ3NDEKTSV4RRFFQ69G5FAV", projectRoomID).Scan(&projectRole, &projectPrimary); err != nil {
		t.Fatal(err)
	}
	var taskRole string
	if err := s.Res.QueryRowContext(ctx, "SELECT role FROM project_rooms WHERE project_uid = ? AND room_id = ?", "01ARZ3NDEKTSV4RRFFQ69G5FAV", taskRoomID).Scan(&taskRole); err != nil {
		t.Fatal(err)
	}
	if projectRole != "project" || projectPrimary != 1 || taskRole != "task" {
		t.Fatalf("project role=%s primary=%d task role=%s", projectRole, projectPrimary, taskRole)
	}
	if err := s.RollbackImportBatch(ctx, rep.BatchID, task.Actor{Type: "system", ID: "importer"}); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	var after int
	if err := s.Res.QueryRowContext(ctx, "SELECT COUNT(*) FROM project_rooms WHERE room_id IN (?, ?)", projectRoomID, taskRoomID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != 0 {
		t.Fatalf("rollback left %d room bindings", after)
	}
}
