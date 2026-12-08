//go:build integration

package integration

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestCancelDurabilityAndDependents(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	project := task.NewID()
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "cxl-" + project, Name: "CXL", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatal(err)
	}
	actor := task.Actor{Type: "human", ID: "leader1"}
	t1, t2, t3 := task.NewID(), task.NewID(), task.NewID()
	replacement := task.NewID()
	for _, id := range []string{t1, t2, t3} {
		if _, err := s.Create(ctx, &task.Task{ID: id, ProjectUID: project, Title: id}, actor); err != nil {
			t.Fatal(err)
		}
	}
	for _, dep := range []string{t2, t3} {
		if _, err := s.DB.ExecContext(ctx, "INSERT INTO task_dependencies (task_id, depends_on_task_id, state, updated_at) VALUES (?, ?, 'pending', NOW(6))", dep, t1); err != nil {
			t.Fatal(err)
		}
	}
	// t3 is already executing: cancellation must flag it, not silently stop it.
	if _, err := s.Claim(ctx, t3, "worker", "w1", 300*time.Second, 0, actor); err != nil {
		t.Fatal(err)
	}
	cancelBody := `{"reason":"superseded","replacement_task_id":"` + replacement + `"}`
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+t1+"/cancel", cancelBody, nil)
	if code != http.StatusOK {
		t.Fatalf("cancel = %d %v", code, body)
	}
	if body["status"] != "cancelled" || body["cancel_reason"] != "superseded" || body["replacement_task_id"] != replacement || body["cancelled_at"] == nil {
		t.Fatalf("cancel fields = %v", body)
	}
	version := body["version"].(float64)
	var st string
	var reconcile bool
	var reason *string
	if err := s.DB.QueryRowContext(ctx, "SELECT status, needs_reconcile, blocked_reason FROM tasks WHERE id = ?", t2).Scan(&st, &reconcile, &reason); err != nil {
		t.Fatal(err)
	}
	if st != "blocked" || !reconcile || reason == nil || *reason != "dependency cancelled" {
		t.Fatalf("dependent t2 = %s reconcile=%v reason=%v", st, reconcile, reason)
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT status, needs_reconcile FROM tasks WHERE id = ?", t3).Scan(&st, &reconcile); err != nil {
		t.Fatal(err)
	}
	if st != "in_progress" || !reconcile {
		t.Fatalf("dependent t3 = %s reconcile=%v", st, reconcile)
	}
	var edges int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_dependencies WHERE depends_on_task_id = ? AND state = 'blocked'", t1).Scan(&edges); err != nil {
		t.Fatal(err)
	}
	if edges != 2 {
		t.Fatalf("blocked edges = %d", edges)
	}
	// Exact retry is idempotent and must not bump the version.
	code, retry := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+t1+"/cancel", cancelBody, nil)
	if code != http.StatusOK || retry["version"].(float64) != version {
		t.Fatalf("idempotent cancel = %d %v", code, retry)
	}
	code, conflict := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+t1+"/cancel", `{"reason":"other"}`, nil)
	if code != http.StatusConflict {
		t.Fatalf("conflicting cancel = %d %v", code, conflict)
	}
	if e, _ := conflict["error"].(map[string]any); e["code"] != "cancellation_conflict" {
		t.Fatalf("conflict code = %v", conflict)
	}
	// Cancellation always carries an audited reason.
	code, noreason := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+t2+"/cancel", `{}`, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("no reason = %d %v", code, noreason)
	}
	// A worker cannot cancel (upstream leader/human decision class r2).
	t4 := task.NewID()
	if _, err := s.Create(ctx, &task.Task{ID: t4, ProjectUID: project, Title: t4}, actor); err != nil {
		t.Fatal(err)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+t4+"/cancel", `{"reason":"nope"}`, map[string]string{"X-Atf-Actor-Type": "worker", "X-Atf-Actor": "w1"})
	if code != http.StatusForbidden {
		t.Fatalf("worker cancel = %d %v", code, body)
	}
}
