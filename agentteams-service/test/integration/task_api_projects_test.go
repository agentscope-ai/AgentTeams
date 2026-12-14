//go:build integration

package integration

import (
	"context"
	"net/http"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestTaskAPICreateAndReassign(t *testing.T) {
	ts, s := newTaskHTTP(t)
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	if _, err := s.CreateProject(context.Background(), &task.Project{UID: project, Key: "api", Name: "API", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatalf("project: %v", err)
	}
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks", `{"project_uid":"`+project+`","title":"created task","priority":2}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if id == "" || body["status"] != "planned" {
		t.Fatalf("create body = %v", body)
	}
	if body["version"].(float64) != 1 {
		t.Fatalf("create version = %v", body["version"])
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/"+id, "", nil)
	if code != http.StatusOK || body["title"] != "created task" {
		t.Fatalf("get = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/prepare", "", nil)
	if code != http.StatusOK || body["status"] != "prepared" {
		t.Fatalf("prepare = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/reassign", `{"assignee_type":"worker","assignee_id":"w1"}`, map[string]string{"If-Match": "2"})
	if code != http.StatusOK || body["assignee_id"] != "w1" || body["version"].(float64) != 3 {
		t.Fatalf("reassign = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/reassign", `{"assignee_type":"worker","assignee_id":"w2"}`, map[string]string{"If-Match": "2"})
	if code != http.StatusConflict {
		t.Fatalf("stale reassign = %d %v", code, body)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/reassign", `{"assignee_type":"worker"}`, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("invalid reassign = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks", `{"project_uid":"`+project+`"}`, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("invalid create = %d", code)
	}
}

func TestProjectAPI(t *testing.T) {
	ts, _ := newTaskHTTP(t)
	team := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", `{"project_key":"p1","name":"Project One","owner_team_id":"`+team+`","project_room_id":"!p1-room:seekdb.test","project_room_kind":"project_room"}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %v", code, body)
	}
	uid, _ := body["project_uid"].(string)
	if uid == "" || body["status"] != "active" || body["version"].(float64) != 1 {
		t.Fatalf("create = %v", body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/projects?owner_scope=team", "", nil)
	if code != http.StatusOK {
		t.Fatalf("list = %d", code)
	}
	if ps, _ := body["projects"].([]any); len(ps) != 1 {
		t.Fatalf("projects = %v", body["projects"])
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/projects/"+uid, "", nil)
	if code != http.StatusOK || body["project_key"] != "p1" {
		t.Fatalf("get = %d %v", code, body)
	}
	// pause user then system; resume user must keep it paused
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/projects/"+uid+"/pause", `{"source":"user"}`, map[string]string{"If-Match": "1"})
	if code != http.StatusOK || body["status"] != "paused" {
		t.Fatalf("pause = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/projects/"+uid+"/pause", `{"source":"system"}`, nil)
	if code != http.StatusOK || body["status"] != "paused" {
		t.Fatalf("pause system = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/projects/"+uid+"/resume", `{"source":"user"}`, nil)
	if code != http.StatusOK || body["status"] != "paused" {
		t.Fatalf("resume user = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/projects/"+uid+"/resume", `{"source":"system"}`, nil)
	if code != http.StatusOK || body["status"] != "active" {
		t.Fatalf("resume system = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/projects/"+uid+"/pause", `{"source":"user"}`, map[string]string{"If-Match": "1"})
	if code != http.StatusConflict {
		t.Fatalf("stale pause = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/projects/"+uid+"/complete", "", nil)
	if code != http.StatusOK || body["status"] != "completed" {
		t.Fatalf("complete = %d %v", code, body)
	}
	code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/projects/01ARZ3NDEKTSV4RRFFQ69G5FAW", "", nil)
	if code != http.StatusNotFound {
		t.Fatalf("unknown project = %d", code)
	}
}
