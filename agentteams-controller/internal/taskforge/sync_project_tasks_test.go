package taskforge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestSyncProjectTasksCreatesParentsFirstAndIsIdempotent(t *testing.T) {
	var mu sync.Mutex
	createdTasks := []map[string]any{}
	projectPosts := 0
	projectExists := false
	taskIDs := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/internal/v1/projects/p1":
			if projectExists {
				_, _ = w.Write([]byte("{\"project_uid\":\"p1\",\"status\":\"active\"}"))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("{\"code\":\"project_not_found\"}"))
		case r.Method == http.MethodPost && r.URL.Path == "/internal/v1/projects":
			projectPosts++
			projectExists = true
			_, _ = w.Write([]byte("{\"project_uid\":\"p1\",\"status\":\"active\"}"))
		case r.Method == http.MethodGet && r.URL.Path == "/internal/v1/tasks":
			raw, _ := json.Marshal(map[string]any{"tasks": tasksPayload(taskIDs)})
			_, _ = w.Write(raw)
		case r.Method == http.MethodPost && r.URL.Path == "/internal/v1/tasks":
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			createdTasks = append(createdTasks, payload)
			if id, ok := payload["id"].(string); ok {
				taskIDs = append(taskIDs, id)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(body)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	c.Token = "test-token"
	c.HTTP = srv.Client()
	cl := Claims{ActorType: ActorSystem, ActorID: "controller-dualwrite", Audience: "agentteams-service", IssuedAt: 1}
	snap := ProjectSnapshot{
		ProjectUID: "p1", ProjectKey: "p1", Title: "P1", TeamID: "team-a", Status: "active",
		Tasks: []TaskSnapshot{
			// child first on purpose: the mirror must create parents first
			{TaskID: "sub", ParentTaskID: "main", Title: "sub", AssigneeID: "w1"},
			{TaskID: "main", Title: "main", AssigneeID: "w1"},
		},
	}
	if err := c.SyncProjectTasks(context.Background(), cl, snap); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if projectPosts != 1 {
		t.Fatalf("project creates = %d", projectPosts)
	}
	if len(createdTasks) != 2 {
		t.Fatalf("task creates = %d: %#v", len(createdTasks), createdTasks)
	}
	if createdTasks[0]["id"] != "main" || createdTasks[1]["id"] != "sub" {
		t.Fatalf("create order = %v, %v", createdTasks[0]["id"], createdTasks[1]["id"])
	}
	if createdTasks[1]["parent_task_id"] != "main" {
		t.Fatalf("sub parent = %v", createdTasks[1]["parent_task_id"])
	}
	if _, has := createdTasks[0]["parent_task_id"]; has {
		t.Fatalf("root task must not carry a parent: %#v", createdTasks[0])
	}
	if createdTasks[0]["assignee_id"] != "w1" || createdTasks[0]["assignee_type"] != "worker" {
		t.Fatalf("assignee mapping = %#v", createdTasks[0])
	}
	// Exact replay: existing rows are skipped, no duplicate creates.
	if err := c.SyncProjectTasks(context.Background(), cl, snap); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if projectPosts != 1 || len(createdTasks) != 2 {
		t.Fatalf("replay wrote again: project=%d tasks=%d", projectPosts, len(createdTasks))
	}
}

func TestSyncProjectTasksReportsUnmaterializedParent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/internal/v1/projects/"):
			_, _ = w.Write([]byte("{\"project_uid\":\"p1\",\"status\":\"active\"}"))
		case r.Method == http.MethodGet && r.URL.Path == "/internal/v1/tasks":
			_, _ = w.Write([]byte("{\"tasks\":[]}"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	c.Token = "t"
	c.HTTP = srv.Client()
	cl := Claims{ActorType: ActorSystem, ActorID: "controller-dualwrite", Audience: "a", IssuedAt: 1}
	err = c.SyncProjectTasks(context.Background(), cl, ProjectSnapshot{
		ProjectUID: "p1",
		Tasks:      []TaskSnapshot{{TaskID: "sub", ParentTaskID: "missing-parent", Title: "sub"}},
	})
	if err == nil || !strings.Contains(err.Error(), "unmaterialized parents") {
		t.Fatalf("err = %v", err)
	}
}

func tasksPayload(ids []string) []map[string]any {
	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		out = append(out, map[string]any{"id": id, "status": "planned"})
	}
	return out
}
