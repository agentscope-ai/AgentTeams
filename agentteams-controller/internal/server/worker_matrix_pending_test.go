package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/test/testutil/mocks"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// A pending task notification whose Task was deleted must leave the Worker's
// pending view, otherwise the runtime keeps re-reading work it can never
// acknowledge.
func TestWorkerMatrixPendingViewSettlesAbsentTask(t *testing.T) {
	ctx := t.Context()
	storage := ossfake.NewMemory()
	worker := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "pending-worker", Namespace: "default"},
		Spec: v1beta1.WorkerSpec{WorkerName: "pending-worker", Runtime: "qwenpaw"}, Status: v1beta1.WorkerStatus{MatrixUserID: "@pending:test"}}
	b := mocks.NewMockWorkerBackend()
	b.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
		return &backend.WorkerResult{Status: backend.StatusRunning, InstanceID: "inst-live", Runtime: "qwenpaw"}, nil
	}
	deps := ServerDeps{Namespace: "default", OSS: storage,
		Client:    fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithObjects(worker).Build(),
		APIReader: fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithObjects(worker).Build(),
		Backend:   backend.NewRegistry([]backend.WorkerBackend{b})}
	h := NewWorkerMatrixHandler(deps, NewTaskRecoveryHandler(nil, deps))
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "pending-worker", WorkerName: "pending-worker"}
	call := func(method, body, etag string) *httptest.ResponseRecorder {
		t.Helper()
		r := withCaller(httptest.NewRequest(method, "/api/v1/runtime/matrix", strings.NewReader(body)), caller)
		if etag == "*" {
			r.Header.Set("If-None-Match", "*")
		} else if etag != "" {
			r.Header.Set("If-Match", etag)
		}
		r.Header.Set("X-AgentTeams-Process-ID", "process-one")
		w := httptest.NewRecorder()
		if method == http.MethodGet {
			h.Get(w, r)
		} else {
			h.Update(w, r)
		}
		return w
	}
	if err := storage.PutObject(ctx, "teams/team-a/shared/tasks/task-live/meta.json", []byte(`{"task_id":"task-live"}`)); err != nil {
		t.Fatal(err)
	}
	start := call(http.MethodPost, `{"action":"start","instance_id":"mock/inst-live","process_id":"process-one"}`, "*")
	if start.Code != 200 {
		t.Fatalf("start: %d %s", start.Code, start.Body)
	}
	var saved struct {
		ETag string `json:"etag"`
	}
	if err := json.Unmarshal(start.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	notification := func(event, task string) service.WorkerMatrixInput {
		return service.WorkerMatrixInput{RoomID: "!room:test", EventID: event, Intent: "task_notification",
			Work:  &service.WorkerMatrixWork{Kind: "task", TeamID: "team-a", TaskID: task},
			Input: service.WorkerMatrixContent{Sender: "@leader:test", Type: "m.room.message", Content: map[string]any{"body": "assigned"}}}
	}
	body, err := json.Marshal(map[string]any{"action": "ingest", "instance_id": "mock/inst-live", "process_id": "process-one",
		"inputs": []service.WorkerMatrixInput{
			notification("$live", "task-live"),
			notification("$gone", "task-gone"),
			{RoomID: "!room:test", EventID: "$say", Intent: "message",
				Input: service.WorkerMatrixContent{Sender: "@human:test", Type: "m.room.message", Content: map[string]any{"body": "continue"}}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	if r := call(http.MethodPost, string(body), saved.ETag); r.Code != 200 {
		t.Fatalf("ingest: %d %s", r.Code, r.Body)
	}
	pending := func() []string {
		t.Helper()
		r := call(http.MethodGet, "", "")
		if r.Code != 200 {
			t.Fatalf("state: %d %s", r.Code, r.Body)
		}
		var view struct {
			State struct {
				Pending []string `json:"pending"`
			} `json:"state"`
		}
		if err := json.Unmarshal(r.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		return view.State.Pending
	}
	want := []string{service.WorkerMatrixEventKey("!room:test", "$live"), service.WorkerMatrixEventKey("!room:test", "$say")}
	if got := pending(); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("pending view = %v, want %v", got, want)
	}
	raw, err := storage.GetObject(ctx, "agents/pending-worker/runtime/matrix/state.json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), service.WorkerMatrixEventKey("!room:test", "$gone")) {
		t.Fatal("read-side settle must not rewrite the persisted pending index")
	}
}
