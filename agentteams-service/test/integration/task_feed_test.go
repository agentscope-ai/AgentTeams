//go:build integration

package integration

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestTaskFeedLoopsEventsApprovals(t *testing.T) {
	ts, s := newTaskHTTP(t)
	ctx := context.Background()
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	const team = "01ARZ3NDEKTSV4RRFFQ69G5FAA"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "feed", Name: "Feed", OwnerScope: "team", OwnerTeamID: team}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatalf("project: %v", err)
	}
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks", `{"project_uid":"`+project+`","title":"feed task"}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("create task = %d %v", code, body)
	}
	taskID, _ := body["id"].(string)
	// seed one loop row directly (loop create API arrives with T5).
	now := time.Now().UTC()
	loopID := task.NewID()
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO loops (id, team_uid, project_uid, name, goal, trigger_json, status, max_iterations, current_iteration, max_human_touch, human_touch_used, min_interval_seconds, max_interval_seconds, version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, 3, 0, 2, 0, 60, 600, 1, ?, ?)",
		loopID, team, project, "loop-one", "goal", `{"kind":"interval"}`, "active", now, now); err != nil {
		t.Fatalf("seed loop: %v", err)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/loops?project_uid="+project, "", nil)
	if code != http.StatusOK {
		t.Fatalf("loops = %d %v", code, body)
	}
	if loops, _ := body["loops"].([]any); len(loops) != 1 {
		t.Fatalf("loops = %v", body["loops"])
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/loops/loop-one", "", nil)
	if code != http.StatusOK || body["name"] != "loop-one" {
		t.Fatalf("loop = %d %v", code, body)
	}
	code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/loops/missing-loop", "", nil)
	if code != http.StatusNotFound {
		t.Fatalf("missing loop = %d", code)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/events?task_id="+taskID, "", nil)
	if code != http.StatusOK {
		t.Fatalf("events = %d %v", code, body)
	}
	if evs, _ := body["events"].([]any); len(evs) < 1 {
		t.Fatalf("events = %v", body["events"])
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+taskID+"/approvals", "", nil)
	if code != http.StatusOK {
		t.Fatalf("request restore = %d %v", code, body)
	}
	approvalID, _ := body["approval_id"].(string)
	if approvalID == "" {
		t.Fatalf("restore body = %v", body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/approvals?subject_id="+taskID, "", nil)
	if code != http.StatusOK {
		t.Fatalf("approvals = %d %v", code, body)
	}
	if list, _ := body["approvals"].([]any); len(list) != 1 {
		t.Fatalf("approvals = %v", body["approvals"])
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/approvals/"+approvalID, "", nil)
	if code != http.StatusOK || body["status"] != "pending" {
		t.Fatalf("approval = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/approvals/"+approvalID+":decide", `{"decision":"approved","comment":"ok"}`, nil)
	if code != http.StatusOK || body["status"] != "approved" {
		t.Fatalf("decide = %d %v", code, body)
	}
}
