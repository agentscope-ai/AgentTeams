package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

func TestTaskRoomContextUsesScopedTaskRecords(t *testing.T) {
	store := ossfake.NewMemory()
	p := newProjectTestHandler(t, store, teamWithRoster("alpha-team"), teamWithRoster("other-team"))
	h := NewTaskRecoveryHandler(p, ServerDeps{})
	putTask(store, "teams/alpha-team/shared/tasks/main/meta.json", taskMeta(map[string]any{"task_id": "main", "task_kind": "main", "room_id": "!task:test", "status": "in_progress"}))
	putTask(store, "teams/alpha-team/shared/tasks/child/meta.json", taskMeta(map[string]any{"task_id": "child", "task_kind": "execution", "room_id": "!task:test", "status": "in_progress", "assigned_to": "dev"}))
	putTask(store, "teams/other-team/shared/tasks/foreign/meta.json", taskMeta(map[string]any{"task_id": "foreign", "task_kind": "main", "room_id": "!foreign:test", "status": "in_progress"}))
	for _, tc := range []struct{ room, want string }{{"!task:test", `"executionTaskId":"child"`}, {"!foreign:test", "{}"}, {"!dm:test", "{}"}} {
		r := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/tasks/room-context?roomId="+tc.room, nil), &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "dev", Team: "alpha-team"})
		w := httptest.NewRecorder()
		h.GetRoomContext(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), tc.want) {
			t.Fatalf("room context %s: %d %s", tc.room, w.Code, w.Body.String())
		}
	}
}

func TestTaskRoomContextRejectsForeignNamespace(t *testing.T) {
	h := NewTaskRecoveryHandler(nil, ServerDeps{Namespace: "local"})
	r := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/tasks/room-context?roomId=!task:test", nil),
		&authpkg.CallerIdentity{Role: authpkg.RoleWorker, Team: "alpha-team", ServiceAccountNamespace: "foreign"})
	w := httptest.NewRecorder()
	h.GetRoomContext(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("foreign namespace: %d %s", w.Code, w.Body.String())
	}
}

func TestTaskRoomContextWithConcurrentAssignments(t *testing.T) {
	for _, tc := range []struct {
		name             string
		statuses         []string
		wantExecution    string
		wantToolConflict bool
	}{
		{"one running with queued assignments", []string{"assigned", "in_progress", "assigned"}, "b", false},
		{"multiple queued assignments", []string{"assigned", "assigned"}, "", true},
		{"multiple running executions", []string{"in_progress", "in_progress"}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := ossfake.NewMemory()
			p := newProjectTestHandler(t, store, teamWithRoster("alpha-team"))
			h := NewTaskRecoveryHandler(p, ServerDeps{})
			putTask(store, "teams/alpha-team/shared/tasks/main/meta.json", taskMeta(map[string]any{"task_id": "main", "task_kind": "main", "room_id": "!task:test"}))
			for i, status := range tc.statuses {
				id := string(rune('a' + i))
				putTask(store, "teams/alpha-team/shared/tasks/"+id+"/meta.json", taskMeta(map[string]any{
					"task_id": id, "task_kind": "execution", "main_task_id": "main",
					"room_id": "!task:test", "status": status, "assigned_to": "dev",
				}))
			}
			r := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/tasks/room-context?roomId=!task:test", nil),
				&authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "dev", Team: "alpha-team"})
			w := httptest.NewRecorder()
			h.GetRoomContext(w, r)
			var binding taskRoomBinding
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &binding) != nil ||
				binding.TaskID != "main" || binding.ExecutionTaskID != tc.wantExecution {
				t.Fatalf("room context: %d %s", w.Code, w.Body.String())
			}
			_, err := h.repeatsPendingRoomTool(r.Context(), "!task:test", &taskCheckpoint{Operation: &taskOperation{Evidence: "[]"}})
			if tc.wantToolConflict && !errors.Is(err, service.ErrWorkerStateConflict) || !tc.wantToolConflict && err != nil {
				t.Fatalf("tool admission error: %v, want conflict %v", err, tc.wantToolConflict)
			}
		})
	}
}

func TestTaskRoomMessageCannotRepeatPendingTaskTool(t *testing.T) {
	store := ossfake.NewMemory()
	p := newProjectTestHandler(t, store, teamWithRoster("alpha-team"))
	h := NewTaskRecoveryHandler(p, ServerDeps{})
	putTask(store, "teams/alpha-team/shared/tasks/main/meta.json", taskMeta(map[string]any{"task_id": "main", "task_kind": "main", "room_id": "!task:test"}))
	putTask(store, "teams/alpha-team/shared/tasks/child/meta.json", taskMeta(map[string]any{
		"task_id": "child", "task_kind": "execution", "room_id": "!task:test", "status": "in_progress", "assigned_to": "dev",
		"execution": taskExecution{Checkpoint: &taskCheckpoint{Operation: &taskOperation{
			State: "started", Evidence: `[{"id":"old","name":"write","arguments_sha256":"write-input"}]`,
		}}},
	}))
	putTask(store, "teams/alpha-team/shared/tasks/queued/meta.json", taskMeta(map[string]any{
		"task_id": "queued", "task_kind": "execution", "room_id": "!task:test", "status": "assigned", "assigned_to": "dev",
		"execution": taskExecution{Checkpoint: &taskCheckpoint{Operation: &taskOperation{
			State: "started", Evidence: `[{"id":"queued","name":"write","arguments_sha256":"queued-input"}]`,
		}}},
	}))
	for _, tc := range []struct {
		room, name, digest string
		repeats            bool
	}{
		{"!task:test", "write", "write-input", true},
		{"!task:test", "write", "queued-input", true},
		{"!task:test", "read", "read-input", false},
		{"!other:test", "write", "write-input", false},
	} {
		r := withCaller(httptest.NewRequest(http.MethodGet, "/", nil), &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "dev", Team: "alpha-team"})
		cp := &taskCheckpoint{Operation: &taskOperation{Evidence: `[{"id":"new","name":"` + tc.name + `","arguments_sha256":"` + tc.digest + `"}]`}}
		got, err := h.repeatsPendingRoomTool(r.Context(), tc.room, cp)
		if err != nil || got != tc.repeats {
			t.Fatalf("%v: repeats=%v, %v", tc, got, err)
		}
	}
}
