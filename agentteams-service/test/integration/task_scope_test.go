//go:build integration

package integration

import (
	"context"
	"net/http"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// A1 (13/30 section 3): project-less tasks with claims-derived scopes, plus
// the project-task regression (dispatch team backfilled from the owner team).
func TestTaskScopeA1(t *testing.T) {
	ts, s := newACLTaskHTTP(t)
	const myTeam, otherTeam = "01ARZ3NDEKTSV4RRFFQ69G5FAW", "01ARZ3NDEKTSV4RRFFQ69G5FAZ"
	creator := aclHeaders("leader", "lead", myTeam)

	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks",
		`{"title":"team task","team_id":"`+myTeam+`","standalone":true,"assignee_type":"worker","assignee_id":"w1"}`, creator)
	if code != http.StatusCreated {
		t.Fatalf("team create = %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if id == "" || body["scope_type"] != "team" || body["team_id"] != myTeam || body["task_kind"] != "main" {
		t.Fatalf("team create view = %v", body)
	}

	// 2. same team can read; 3. stranger gets 404 (hidden, not 403).
	if code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/"+id, "", aclHeaders("worker", "w2", myTeam)); code != http.StatusOK {
		t.Fatalf("team member get = %d", code)
	}
	if code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/"+id, "", aclHeaders("worker", "w3", otherTeam)); code != http.StatusNotFound {
		t.Fatalf("stranger get = %d, want 404", code)
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks",
		`{"title":"personal","standalone":true}`, aclHeaders("human", "h1", ""))
	if code != http.StatusCreated {
		t.Fatalf("principal create = %d %v", code, body)
	}
	pid, _ := body["id"].(string)
	if body["scope_type"] != "principal" || body["scope_id"] != "h1" {
		t.Fatalf("principal view = %v", body)
	}
	if code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/"+pid, "", aclHeaders("human", "h2", "")); code != http.StatusNotFound {
		t.Fatalf("principal stranger = %d, want 404", code)
	}
	if code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/"+pid, "", aclHeaders("human", "h1", "")); code != http.StatusOK {
		t.Fatalf("principal creator = %d, want 200", code)
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks",
		`{"title":"agent task","standalone":true}`, aclHeaders("agent", "agent-x", ""))
	if code != http.StatusCreated || body["scope_type"] != "agent" || body["scope_id"] != "agent-x" {
		t.Fatalf("agent create = %d %v", code, body)
	}

	// 6. impersonation guard: a non-admin caller cannot scope a task to a
	// foreign team. Workers are already barred from task creation entirely.
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks",
		`{"title":"impersonation","team_id":"`+myTeam+`","standalone":true}`, aclHeaders("leader", "other-lead", otherTeam))
	if code != http.StatusForbidden {
		t.Fatalf("impersonation = %d, want 403", code)
	}

	if code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks", "", aclHeaders("worker", "w1", myTeam)); code != http.StatusForbidden {
		t.Fatalf("list unfiltered = %d, want 403", code)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks?team_id="+myTeam, "", aclHeaders("worker", "w1", myTeam))
	if code != http.StatusOK {
		t.Fatalf("list own team = %d %v", code, body)
	}
	if tasks, _ := body["tasks"].([]any); len(tasks) != 1 {
		t.Fatalf("list own team = %v", body["tasks"])
	}
	if code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks?team_id="+otherTeam, "", aclHeaders("worker", "w1", myTeam)); code != http.StatusNotFound {
		t.Fatalf("list other team = %d, want 404", code)
	}

	project := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	if _, err := s.CreateProject(context.Background(), &task.Project{UID: project, Key: "scope", Name: "Scope", OwnerScope: "team", OwnerTeamID: myTeam}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatalf("project: %v", err)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks",
		`{"title":"project task","project_uid":"`+project+`"}`, creator)
	if code != http.StatusCreated {
		t.Fatalf("project task = %d %v", code, body)
	}
	if body["team_id"] != myTeam || body["scope_type"] != "team" {
		t.Fatalf("project task view = %v", body)
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks",
		`{"title":"child","task_kind":"execution","main_task_id":"`+id+`","standalone":true}`, creator)
	if code != http.StatusCreated || body["main_task_id"] != id {
		t.Fatalf("execution create = %d %v", code, body)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks",
		`{"title":"bad main","main_task_id":"nope"}`, creator)
	if code != http.StatusBadRequest {
		t.Fatalf("unknown main = %d, want 400", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks",
		`{"id":"selfmain","title":"self main","main_task_id":"selfmain"}`, creator)
	if code != http.StatusBadRequest {
		t.Fatalf("self main = %d, want 400", code)
	}
}
