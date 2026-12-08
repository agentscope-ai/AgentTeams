//go:build integration

package integration

import (
	"context"
	"net/http"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestUnblockHTTP_Attention(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "ub", Name: "UB", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"u1", "u2"} {
		if _, err := s.Create(ctx, &task.Task{ID: id, ProjectUID: project, Title: id}, task.Actor{Type: "human", ID: "h1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.ExecContext(ctx, "UPDATE tasks SET status = 'blocked' WHERE id = ?", id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO task_unblock_conditions (task_id, kind, ref_id, ready_at, satisfied_at, created_at, updated_at) VALUES (?, 'attention', NULL, NULL, NULL, NOW(6), NOW(6))", "u1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO task_unblock_conditions (task_id, kind, ref_id, ready_at, satisfied_at, created_at, updated_at) VALUES (?, 'time', NULL, DATE_ADD(NOW(6), INTERVAL 1 HOUR), NULL, NOW(6), NOW(6))", "u2"); err != nil {
		t.Fatal(err)
	}
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/u1/unblock", "", nil)
	if code != http.StatusOK {
		t.Fatalf("unblock = %d %v", code, body)
	}
	got, err := s.Get(ctx, "u1")
	if err != nil || got.Status != task.StatePlanned {
		t.Fatalf("task = %+v err=%v", got, err)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/u2/unblock", "", nil)
	if code != http.StatusConflict {
		t.Fatalf("manual non-attention = %d %v", code, body)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/u1/unblock", "", nil)
	if code != http.StatusConflict {
		t.Fatalf("repeat unblock = %d", code)
	}
}
