package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

func TestSameStepSupplements(t *testing.T) {
	store := ossfake.NewMemory()
	ctx := t.Context()

	input := service.WorkerMatrixInput{RoomID: "!r", EventID: "$a", Input: service.WorkerMatrixContent{Type: service.GroupControlEvent, Content: map[string]any{"action": "steer", "body": "MARKER"}}}
	for range 2 {
		if err := saveTaskSupplement(ctx, store, "alice", "team", "exec-a", input); err != nil {
			t.Fatal(err)
		}
	}
	input.EventID = "$b"
	input.Input.Content["body"] = "SECOND"
	if err := saveTaskSupplement(ctx, store, "alice", "team", "exec-a", input); err != nil {
		t.Fatal(err)
	}
	input.EventID = "$media"
	input.Input.Content["msgtype"] = "m.file"
	input.Input.Content["body"] = "secret.txt"
	if err := saveTaskSupplement(ctx, store, "alice", "team", "exec-a", input); err != nil {
		t.Fatal(err)
	}
	old := projectTaskMeta{TaskID: "exec-a", StepID: "Y", AssignedTo: "alice"}
	current := projectTaskMeta{TaskID: "exec-b", StepID: "Y", AssignedTo: "alice", RevisionOf: "exec-a"}
	attempts := map[string]taskBeginAttempt{"exec-a": {projectTaskMeta: old}}
	check := func(want string) {
		t.Helper()
		got, err := revisionSupplements(ctx, store, "alice", "team", "!r", current, attempts)
		if err != nil || got != want {
			t.Fatalf("got %q %v, want %q", got, err, want)
		}
	}
	check("MARKER\nSECOND")
	current.StepID = "X"
	check("")
	current.StepID = "Y"
	current.AssignedTo = "bob"
	check("")
	current.AssignedTo = "alice"
	current.RevisionOf = ""
	check("")
	current.ReworkOf = "exec-a"
	check("MARKER\nSECOND")
	current.ReworkOf = "intermediate"
	attempts["intermediate"] = taskBeginAttempt{projectTaskMeta: projectTaskMeta{TaskID: "intermediate", StepID: "Y", AssignedTo: "bob", RevisionOf: "exec-a"}}
	check("")
}

func TestBeginReworkedTaskIncludesConfirmedTextOnlyForTheOwner(t *testing.T) {
	store := ossfake.NewMemory()
	const room = "!room:example.org"
	old := map[string]any{"task_id": "old", "assigned_to": "dev", "step_id": "A", "rework_to": "t1"}
	main := map[string]any{"task_id": "main", "task_kind": "main", "status": "in_progress", "room_id": room,
		"tasks":         []any{map[string]any{"task_id": "t1", "assigned_to": "dev", "step_id": "A", "rework_of": "old", "status": "in_progress"}},
		"task_attempts": map[string]any{"old": old}}
	putTask(store, taskMetaKeys("main", "alpha-team")[0], main)
	putTask(store, taskMetaKey, taskMeta(map[string]any{
		"status": "in_progress", "assigned_to": "dev", "task_kind": "execution", "project_id": "", "main_task_id": "main", "spec": "base",
		"execution": map[string]any{"generation": 1, "instance_id": "instance-1", "process_id": "process-1", "state": "active"},
	}))
	input := service.WorkerMatrixInput{RoomID: room, EventID: "$confirmed", Input: service.WorkerMatrixContent{Type: service.GroupControlEvent, Content: map[string]any{"action": "steer", "body": "PRIVATE_MARKER"}}}
	if err := saveTaskSupplement(t.Context(), store, "dev", "alpha-team", "old", input); err != nil {
		t.Fatal(err)
	}
	h := newProjectTestHandler(t, store, team("alpha-team"))
	h.recovery = NewTaskRecoveryHandler(h, ServerDeps{})
	h.recovery.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return "instance-1", "qwenpaw", nil
	}
	input.EventID = "$active"
	input.Input.Content["body"] = "ACTIVE_MARKER"
	if err := saveTaskSupplement(t.Context(), store, "dev", "alpha-team", "t1", input); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{1, 1, 0, 0} {
		switch i {
		case 2:
			old["assigned_to"] = "other"
		case 3:
			delete(main, "task_attempts")
		}
		putTask(store, taskMetaKeys("main", "alpha-team")[0], main)
		r := httptest.NewRequest("POST", "/api/v1/tasks/t1/begin?team=alpha-team", nil)
		r.SetPathValue("id", "t1")
		r.Header.Set("X-AgentTeams-Process-ID", "process-1")
		w := httptest.NewRecorder()
		h.BeginTask(w, withCaller(r, &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "dev", Team: "alpha-team"}))
		var result struct{ Task taskResource }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || strings.Count(result.Task.Spec, "PRIVATE_MARKER") != want {
			t.Fatalf("begin: %d %s", w.Code, w.Body)
		}
		if strings.Count(result.Task.Spec, "ACTIVE_MARKER") != 1 {
			t.Fatal("confirmed supplement missing or repeated on resume")
		}
		data, err := store.GetObject(t.Context(), taskMetaKey)
		if err != nil || strings.Contains(string(data), "_MARKER") {
			t.Fatal("private text persisted in shared metadata")
		}
	}
}
