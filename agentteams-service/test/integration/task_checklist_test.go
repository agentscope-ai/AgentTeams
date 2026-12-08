//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// P2 checklist A+ HTTP integration: CAS, limits and the accept gate.

func checklistBody(items ...map[string]any) string {
	raw, _ := json.Marshal(map[string]any{"items": items})
	return string(raw)
}

func itemsJSON(n int) string {
	parts := make([]string, 0, n)
	for i := 0; i < n; i++ {
		parts = append(parts, fmt.Sprintf(`{"text":"step %d","done":false}`, i))
	}
	return `{"items":[` + strings.Join(parts, ",") + `]}`
}

func TestTaskHandlerChecklistCASAndLimits(t *testing.T) {
	ts, s := newTaskHTTP(t)
	mustTask(t, s, "c1")

	code, body := httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/c1/checklist", "", nil)
	if code != http.StatusOK || body["total"].(float64) != 0 || body["done"].(float64) != 0 {
		t.Fatalf("empty get = %d %v", code, body)
	}
	if items, _ := body["items"].([]any); len(items) != 0 {
		t.Fatalf("empty items = %v", items)
	}
	if body["version"].(float64) != 1 {
		t.Fatalf("version = %v, want 1", body["version"])
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/c1/checklist",
		checklistBody(map[string]any{"text": "a", "done": true}, map[string]any{"text": "b", "done": false}), nil)
	if code != http.StatusOK || body["version"].(float64) != 2 {
		t.Fatalf("write = %d %v", code, body)
	}

	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/c1/checklist", "", nil)
	if code != http.StatusOK || body["done"].(float64) != 1 || body["total"].(float64) != 2 {
		t.Fatalf("get = %d %v", code, body)
	}
	items := body["items"].([]any)
	if items[0].(map[string]any)["text"] != "a" || items[0].(map[string]any)["done"] != true {
		t.Fatalf("item0 = %v", items[0])
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/c1/checklist",
		checklistBody(map[string]any{"text": "a", "done": true}, map[string]any{"text": "b", "done": false}, map[string]any{"text": "c", "done": false}),
		map[string]string{"If-Match": "2"})
	if code != http.StatusOK || body["version"].(float64) != 3 {
		t.Fatalf("cas write = %d %v", code, body)
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/c1/checklist",
		checklistBody(map[string]any{"text": "hacked"}),
		map[string]string{"If-Match": "2"})
	if code != http.StatusConflict {
		t.Fatalf("stale cas = %d %v", code, body)
	}
	if errObj, _ := body["error"].(map[string]any); errObj["code"] != "conflict_version" {
		t.Fatalf("stale error = %v", body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/c1/checklist", "", nil)
	if body["done"].(float64) != 1 || body["total"].(float64) != 3 || body["version"].(float64) != 3 {
		t.Fatalf("after conflict = %v", body)
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/c1/checklist", itemsJSON(task.ChecklistMaxItems+1), nil)
	if code != http.StatusBadRequest {
		t.Fatalf("too many = %d %v", code, body)
	}
	if errObj, _ := body["error"].(map[string]any); errObj["code"] != "checklist_too_many_items" {
		t.Fatalf("too many error = %v", body)
	}

	longText := strings.Repeat("x", 501)
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/c1/checklist",
		`{"items":[{"text":"`+longText+`"}]}`, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("too long = %d %v", code, body)
	}
	if errObj, _ := body["error"].(map[string]any); errObj["code"] != "checklist_item_too_long" {
		t.Fatalf("too long error = %v", body)
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/c1/checklist",
		`{"items":[{"text":"   "}]}`, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("empty = %d %v", code, body)
	}
	if errObj, _ := body["error"].(map[string]any); errObj["code"] != "checklist_item_empty" {
		t.Fatalf("empty error = %v", body)
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/c1/checklist", `{"items":[]}`,
		map[string]string{"If-Match": "3"})
	if code != http.StatusOK {
		t.Fatalf("clear = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/c1/checklist", "", nil)
	if body["total"].(float64) != 0 || body["done"].(float64) != 0 {
		t.Fatalf("after clear = %v", body)
	}

	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/nope/checklist", `{"items":[]}`, nil)
	if code != http.StatusNotFound {
		t.Fatalf("missing = %d", code)
	}
	_ = s
}

func TestTaskHandlerChecklistAcceptGate(t *testing.T) {
	ts, s := newTaskHTTP(t)

	mustTask(t, s, "g1")
	mustTransition(t, s, "g1", task.ActionStart, task.TransitionOpts{})
	mustTransition(t, s, "g1", task.ActionSubmit, task.TransitionOpts{SubmissionID: "sub-g1"})
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/g1/checklist",
		checklistBody(map[string]any{"text": "a", "done": true}, map[string]any{"text": "b", "done": false}), nil)
	if code != http.StatusOK {
		t.Fatalf("write = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/g1/accept", "", nil)
	if code != http.StatusConflict {
		t.Fatalf("accept incomplete = %d %v", code, body)
	}
	if errObj, _ := body["error"].(map[string]any); errObj["code"] != "checklist_incomplete" {
		t.Fatalf("accept error = %v", body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/g1", "", nil)
	if body["status"] != "submitted" {
		t.Fatalf("status after refused accept = %v", body["status"])
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/g1/checklist",
		checklistBody(map[string]any{"text": "a", "done": true}, map[string]any{"text": "b", "done": true}),
		map[string]string{"If-Match": "4"})
	if code != http.StatusOK {
		t.Fatalf("complete = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/g1/accept", "", nil)
	if code != http.StatusOK || body["status"] != "completed" {
		t.Fatalf("accept complete = %d %v", code, body)
	}

	mustTask(t, s, "g2")
	mustTransition(t, s, "g2", task.ActionStart, task.TransitionOpts{})
	mustTransition(t, s, "g2", task.ActionSubmit, task.TransitionOpts{SubmissionID: "sub-g2"})
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/g2/accept", "", nil)
	if code != http.StatusOK || body["status"] != "completed" {
		t.Fatalf("accept no checklist = %d %v", code, body)
	}
}
