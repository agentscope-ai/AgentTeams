//go:build integration

package integration

import (
	"context"
	"net/http"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestTaskCheckpointOutboxAndRestore(t *testing.T) {
	ts, s := newTaskHTTP(t)
	ctx := context.Background()
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "ckpt", Name: "Ckpt", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatalf("project: %v", err)
	}
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks", `{"project_uid":"`+project+`","title":"checkpoint task","priority":2}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %v", code, body)
	}
	id, _ := body["id"].(string)
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/checkpoints", `{"kind":"manual","name":"before"}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("checkpoint create = %d %v", code, body)
	}
	cp1, _ := body["checkpoint_id"].(string)
	if cp1 == "" {
		t.Fatalf("checkpoint body = %v", body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/"+id+"/checkpoints/"+cp1, "", nil)
	if code != http.StatusOK || body["kind"] != "manual" {
		t.Fatalf("checkpoint get = %d %v", code, body)
	}
	// planned -> in_progress -> submitted -> blocked (auto checkpoint + outbox each)
	for _, step := range []struct{ path, body string }{
		{"/start", ""},
		{"/submit", `{"submission_id":"sub-1"}`},
		{"/block", `{"reason":"waiting on dependency"}`},
	} {
		code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+step.path, step.body, nil)
		if code != http.StatusOK {
			t.Fatalf("transition %s = %d %v", step.path, code, body)
		}
	}
	var autos int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_checkpoints WHERE task_id = ? AND kind = 'auto'", id).Scan(&autos); err != nil {
		t.Fatalf("count auto checkpoints: %v", err)
	}
	if autos < 3 {
		t.Fatalf("auto checkpoints = %d, want >= 3", autos)
	}
	var outbox int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_outbox WHERE task_id = ?", id).Scan(&outbox); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if outbox < 3 {
		t.Fatalf("outbox rows = %d, want >= 3", outbox)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/checkpoints/"+cp1+":restore", `{"dry_run":true}`, nil)
	if code != http.StatusOK || body["dry_run"] != true || body["to_status"] != "planned" {
		t.Fatalf("dry run = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/checkpoints/"+cp1+":restore", `{}`, nil)
	if code != http.StatusConflict {
		t.Fatalf("restore without approval = %d %v", code, body)
	}
	if errObj, _ := body["error"].(map[string]any); errObj["code"] != "approval_required" {
		t.Fatalf("restore error = %v", body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/approvals", "", nil)
	if code != http.StatusOK {
		t.Fatalf("request restore = %d %v", code, body)
	}
	approvalID, _ := body["approval_id"].(string)
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/approvals/"+approvalID+":decide", `{"decision":"approved"}`, nil)
	if code != http.StatusOK {
		t.Fatalf("approve = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/checkpoints/"+cp1+":restore", `{"approval_id":"`+approvalID+`"}`, nil)
	if code != http.StatusOK {
		t.Fatalf("restore = %d %v", code, body)
	}
	if tk, _ := body["task"].(map[string]any); tk["status"] != "planned" {
		t.Fatalf("restored task = %v", body["task"])
	}
	var pre int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_checkpoints WHERE task_id = ? AND kind = 'pre_restore'", id).Scan(&pre); err != nil {
		t.Fatalf("count pre_restore: %v", err)
	}
	if pre != 1 {
		t.Fatalf("pre_restore checkpoints = %d, want 1", pre)
	}
	// L585 (16 section 10): restore must not delete history - the rollback
	// target survives, pinned so GC cannot prune it.
	var pinned int
	if err := s.DB.QueryRowContext(ctx, "SELECT pinned FROM task_checkpoints WHERE task_id = ? AND checkpoint_id = ?", id, cp1).Scan(&pinned); err != nil {
		t.Fatalf("restore deleted the target checkpoint: %v", err)
	}
	if pinned != 1 {
		t.Fatalf("target pinned = %d, want 1", pinned)
	}
	_ = task.ErrCheckpointNotFound
}
