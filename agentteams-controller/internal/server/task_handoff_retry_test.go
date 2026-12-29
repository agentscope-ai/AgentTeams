package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

func TestFailedHandoffCanRetryOnlyTheSameUnplannedTask(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		op    *taskOperation
		plan  bool
		want  string
		retry bool
	}{
		{"failed before planning", "failed", nil, false, "failed", true},
		{"unresolved planning operation", "failed", &taskOperation{State: "unknown"}, false, "failed", false},
		{"still running", "active", nil, false, "running", false},
		{"plan already persisted", "failed", nil, true, "completed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, store, d := pendingHandoff(t)
			start := service.WorkerStart{InstanceID: "instance", ProcessID: "process", Runtime: "qwenpaw"}
			matrix := service.WorkerMatrixStore{Storage: store}
			if _, _, err := matrix.Start(t.Context(), "lead-runtime", start, ""); err != nil {
				t.Fatal(err)
			}
			d.NativeStart = &start
			run := taskExecution{State: tc.state, Generation: 1, InstanceID: start.InstanceID, ProcessID: start.ProcessID,
				Runtime: start.Runtime, RecoveryFailures: maxMatrixExecutionRetries + 1}
			if tc.op != nil {
				run.Checkpoint = &taskCheckpoint{Operation: tc.op}
			}
			putTaskRecord(store, "agents/lead-runtime/runtime/matrix/events/"+service.WorkerMatrixEventKey(d.Event.RoomID, d.MatrixEventID)+".json",
				map[string]any{"schema_version": 1, "kind": "WorkerMatrixEvent", "member_prefix": "agents/lead-runtime",
					"room_id": d.Event.RoomID, "event_id": d.MatrixEventID, "execution": run})
			metaKey := "teams/alpha/shared/tasks/main/meta.json"
			if err := store.DeleteObject(t.Context(), metaKey); err != nil {
				t.Fatal(err)
			}
			d.Event.Tasks[0].Title, d.Event.Tasks[0].Spec = "Original title", "Original research task"
			if err := h.registerHandoffTasks(t.Context(), d.Event); err != nil {
				t.Fatal(err)
			}
			if tc.plan {
				task, err := h.read(t.Context(), metaKey)
				if err != nil {
					t.Fatal(err)
				}
				task["task_plan"] = map[string]any{"id": "plan"}
				putTaskRecord(store, metaKey, task)
			}
			h.advance(t.Context(), &d, func() error { return nil })
			if d.Status != tc.want || d.HandoffRetryable != tc.retry {
				t.Fatalf("status=%s retryable=%v; want %s/%v", d.Status, d.HandoffRetryable, tc.want, tc.retry)
			}
			key := coordinationPending + d.Event.ID + ".json"
			data, _ := json.Marshal(d)
			if err := store.PutObject(t.Context(), key, data); err != nil {
				t.Fatal(err)
			}
			project := NewTaskHandler(h.deps.Client, h.deps.Namespace, store)
			project.coordination = h
			call := func(nativeID string, role string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodPost, "/retry-handoff?team=alpha", strings.NewReader(`{"nativeId":"`+nativeID+`"}`))
				r.SetPathValue("id", "main")
				w := httptest.NewRecorder()
				project.RetryTaskHandoff(w, withCaller(r, &authpkg.CallerIdentity{Role: role, Username: "fixture"}))
				return w
			}
			if w := call("matrix:$first", authpkg.RoleTeamLeader); w.Code != http.StatusForbidden {
				t.Fatalf("leader turned replay into an agent tool: %d %s", w.Code, w.Body.String())
			}
			if !tc.retry {
				if w := call("matrix:$first", authpkg.RoleAdmin); w.Code != http.StatusConflict {
					t.Fatalf("unsafe retry: %d %s", w.Code, w.Body.String())
				}
				return
			}
			r := httptest.NewRequest(http.MethodGet, "/tasks/main?team=alpha", nil)
			r.SetPathValue("id", "main")
			w := httptest.NewRecorder()
			project.GetTaskResource(w, withCaller(r, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin}))
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"retryNativeId":"matrix:$first"`) {
				t.Fatalf("public task did not expose the failed attempt: %d %s", w.Code, w.Body.String())
			}
			if w := call("matrix:$wrong", authpkg.RoleAdmin); w.Code != http.StatusConflict {
				t.Fatalf("stale attempt was accepted: %d %s", w.Code, w.Body.String())
			}
			h.step(t.Context(), key)
			before, _ := store.GetObject(t.Context(), metaKey)
			var clicks sync.WaitGroup
			for range 6 {
				clicks.Go(func() {
					if w := call("matrix:$first", authpkg.RoleAdmin); w.Code != http.StatusAccepted {
						t.Errorf("retry: %d %s", w.Code, w.Body.String())
					}
				})
			}
			clicks.Wait()
			if h.outboxDefer.waiting(key, time.Now().Add(3*time.Second)) {
				t.Fatal("operator retry hidden behind a stale failed handoff")
			}
			stored, _ := store.GetObject(t.Context(), key)
			var after coordinationDelivery
			if err := json.Unmarshal(stored, &after); err != nil {
				t.Fatal(err)
			}
			if after.Event.ID != d.Event.ID || after.Event.Tasks[0] != d.Event.Tasks[0] || after.Replays != 1 || after.NativeID != "" || after.Status != "queued" || after.HandoffRetryable {
				t.Fatalf("retry duplicated or changed work: %+v", after)
			}
			same, _ := store.GetObject(t.Context(), metaKey)
			if string(same) != string(before) {
				t.Fatal("retry modified the original task")
			}
		})
	}
}
