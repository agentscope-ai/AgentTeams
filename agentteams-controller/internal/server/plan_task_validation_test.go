package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

// Plan writes validate task entries before they reach project meta (#1689).
// The TeamHarness reference (_normalize_task) and this handler share one
// contract, plugins/teamharness/contracts/task-transitions.json. A node that
// receives a status outside it has no transition row, so no taskflow action
// can ever move it out of that status.

var planTaskContractStatuses = []string{
	"planned", "prepared", "assigned", "in_progress", "submitted",
	"completed", "revision", "blocked", "cancelled",
}

func assertPlanTaskStatusError(t *testing.T, err error, taskID, status string) {
	t.Helper()
	if err == nil {
		t.Fatalf("task %s status %q accepted, want a rejection", taskID, status)
	}
	for _, want := range append([]string{taskID, "'" + status + "'"}, planTaskContractStatuses...) {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not name %q", err.Error(), want)
		}
	}
}

func TestNormalizeReplanTasksStatusContract(t *testing.T) {
	for _, status := range planTaskContractStatuses {
		tasks, err := normalizeReplanTasks([]json.RawMessage{json.RawMessage(`{"taskId":"a","status":"` + status + `"}`)}, nil)
		if err != nil || len(tasks) != 1 || tasks[0].Status != status {
			t.Fatalf("contract status %q rejected: %+v %v", status, tasks, err)
		}
	}
	// pending stays the accepted alias of planned; an absent status defaults.
	for _, raw := range []string{`{"taskId":"a","status":"pending"}`, `{"taskId":"a"}`} {
		tasks, err := normalizeReplanTasks([]json.RawMessage{json.RawMessage(raw)}, nil)
		if err != nil || len(tasks) != 1 || tasks[0].Status != "planned" {
			t.Fatalf("%s: %+v %v, want planned", raw, tasks, err)
		}
	}
	// Spellings that are legal elsewhere (project status, loop status, the
	// frontend enum, JSON booleans) but are not task statuses.
	for _, status := range []string{"running", "in-progress", " Planned ", "true"} {
		_, err := normalizeReplanTasks([]json.RawMessage{json.RawMessage(`{"taskId":"fe-1","status":` + strconv.Quote(status) + `}`)}, nil)
		assertPlanTaskStatusError(t, err, "fe-1", status)
	}
	_, err := normalizeReplanTasks([]json.RawMessage{json.RawMessage(`{"taskId":"fe-1","status":true}`)}, nil)
	assertPlanTaskStatusError(t, err, "fe-1", "true")
}

func TestNormalizeReplanTasksRequiresExplicitStatusForUnknownPrevious(t *testing.T) {
	// A node that received a non-contract status before this check existed
	// is not carried forward silently: the replan has to say what the node
	// is now, and an explicit contract status repairs it.
	previous := map[string]projectTaskMeta{
		"fe-1": {TaskID: "fe-1", Title: "Frontend", AssignedTo: "@dev:test", Status: "running"},
	}
	_, err := normalizeReplanTasks([]json.RawMessage{json.RawMessage(`{"taskId":"fe-1"}`)}, previous)
	assertPlanTaskStatusError(t, err, "fe-1", "running")

	repaired, err := normalizeReplanTasks([]json.RawMessage{json.RawMessage(`{"taskId":"fe-1","status":"planned"}`)}, previous)
	if err != nil || len(repaired) != 1 || repaired[0].Status != "planned" ||
		repaired[0].Title != "Frontend" || repaired[0].AssignedTo != "@dev:test" {
		t.Fatalf("explicit contract status must repair the node: %+v %v", repaired, err)
	}
}

func TestNormalizeReplanTasksDependsOnMustBeList(t *testing.T) {
	for _, field := range []string{"dependsOn", "depends_on"} {
		for _, value := range []string{`"be-1"`, `5`, `true`} {
			entry := json.RawMessage(`{"taskId":"fe-1","` + field + `":` + value + `}`)
			_, err := normalizeReplanTasks([]json.RawMessage{json.RawMessage(`{"taskId":"be-1"}`), entry}, nil)
			if err == nil || !strings.Contains(err.Error(), "fe-1") || !strings.Contains(err.Error(), "dependsOn") {
				t.Fatalf("%s=%s accepted: %v", field, value, err)
			}
		}
	}
	// A null and a list keep their meaning: inherit nothing new, and list ids.
	tasks, err := normalizeReplanTasks([]json.RawMessage{
		json.RawMessage(`{"taskId":"be-1"}`),
		json.RawMessage(`{"taskId":"fe-1","dependsOn":null}`),
		json.RawMessage(`{"taskId":"ct-1","depends_on":["be-1"]}`),
	}, nil)
	if err != nil || len(tasks) != 3 || len(tasks[1].DependsOn) != 0 || len(tasks[2].DependsOn) != 1 {
		t.Fatalf("null and list dependsOn must stay accepted: %+v %v", tasks, err)
	}
}

func replanProjectForTest(t *testing.T, store *ossfake.Memory, body string) *httptest.ResponseRecorder {
	t.Helper()
	h := newProjectTestHandler(t, store)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/p1/replan", strings.NewReader(body))
	req.SetPathValue("id", "p1")
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	rec := httptest.NewRecorder()
	h.ReplanProject(rec, req)
	return rec
}

func TestReplanProject_StatusOutsideContract400(t *testing.T) {
	for _, status := range []string{"running", "in-progress"} {
		store := ossfake.NewMemory()
		putProject(store, "shared/projects/p1/meta.json", map[string]any{
			"project_id": "p1", "title": "P1", "status": "active", "plan_type": "dag", "tasks": []map[string]any{},
		})
		before, _ := store.GetObject(context.Background(), "shared/projects/p1/meta.json")
		rec := replanProjectForTest(t, store, `{"tasks":[{"taskId":"t1","status":"`+status+`"}]}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "'"+status+"'") {
			t.Fatalf("status %q: code=%d body=%s, want 400 naming the value", status, rec.Code, rec.Body.String())
		}
		after, _ := store.GetObject(context.Background(), "shared/projects/p1/meta.json")
		if string(canonicalProjectMetaNoAudit(t, after)) != string(canonicalProjectMetaNoAudit(t, before)) {
			t.Fatalf("rejected replan changed the project: %s", after)
		}
	}
}

func TestReplanProject_NonListDependsOn400(t *testing.T) {
	store := ossfake.NewMemory()
	putProject(store, "shared/projects/p1/meta.json", map[string]any{
		"project_id": "p1", "title": "P1", "status": "active", "plan_type": "dag", "tasks": []map[string]any{},
	})
	before, _ := store.GetObject(context.Background(), "shared/projects/p1/meta.json")
	rec := replanProjectForTest(t, store, `{"tasks":[{"taskId":"t1","dependsOn":"t1"}]}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "t1") {
		t.Fatalf("code=%d body=%s, want 400 naming the task", rec.Code, rec.Body.String())
	}
	after, _ := store.GetObject(context.Background(), "shared/projects/p1/meta.json")
	if string(canonicalProjectMetaNoAudit(t, after)) != string(canonicalProjectMetaNoAudit(t, before)) {
		t.Fatalf("rejected replan changed the project: %s", after)
	}
}

func TestReplanProject_RepairsNodeWithUnknownStatus(t *testing.T) {
	store := ossfake.NewMemory()
	putProject(store, "shared/projects/p1/meta.json", map[string]any{
		"project_id": "p1", "title": "P1", "status": "active", "plan_type": "dag",
		"tasks": []map[string]any{{"task_id": "t1", "title": "T1", "status": "running", "depends_on": []string{}}},
	})
	// Carrying the node without saying what it is now is rejected.
	rejected := replanProjectForTest(t, store, `{"tasks":[{"taskId":"t1"}]}`)
	if rejected.Code != http.StatusBadRequest {
		t.Fatalf("code=%d body=%s, want 400", rejected.Code, rejected.Body.String())
	}
	// An explicit contract status repairs it and keeps the other fields.
	rec := replanProjectForTest(t, store, `{"tasks":[{"taskId":"t1","status":"planned"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	data, _ := store.GetObject(context.Background(), "shared/projects/p1/meta.json")
	var project struct {
		Tasks []struct {
			TaskID string `json:"task_id"`
			Title  string `json:"title"`
			Status string `json:"status"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(data, &project); err != nil || len(project.Tasks) != 1 {
		t.Fatalf("replanned meta=%s (%v)", data, err)
	}
	if node := project.Tasks[0]; node.Status != "planned" || node.Title != "T1" {
		t.Fatalf("node not repaired: %+v", node)
	}
}
