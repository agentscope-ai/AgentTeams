package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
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

func TestWorkerMatrixPendingViewKeepsRecoverableMessages(t *testing.T) {
	f := newMatrixExecutionFixture(t, &service.WorkerMatrixWork{Kind: "message"})
	ctx := t.Context()
	const name = "runtime-alice"
	input, err := f.h.store.Input(ctx, name, f.key)
	if err != nil {
		t.Fatal(err)
	}
	input.InputState = "native_committed"
	input.NativeCommit = &service.WorkerMatrixNativeCommit{NativeRef: "session/row"}
	for _, execution := range []string{
		`null`, `{"state":"needs_verification"}`, `{"state":"running","checkpoint":{"delivery":"pending"}}`, `{"checkpoint":"malformed"}`,
	} {
		input.Execution = json.RawMessage(execution)
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.storage.PutObject(ctx, f.objectKey(), body); err != nil {
			t.Fatal(err)
		}
		if hide, _ := f.h.probePending(ctx, name, f.key); hide {
			t.Fatalf("native receipt hid recoverable execution %s", execution)
		}
	}
}

func TestWorkerMatrixPendingViewSkipsSettledBackfillAnchors(t *testing.T) {
	for _, intent := range []string{"message", "context"} {
		t.Run(intent, func(t *testing.T) {
			f := newMatrixExecutionFixture(t, nil)
			ctx := t.Context()
			const name = "runtime-alice"
			input, err := f.h.store.Input(ctx, name, f.key)
			if err != nil {
				t.Fatal(err)
			}
			if intent == "message" {
				// A later limited sync can overlap an already admitted execution.
				f.expect("claim", nil, 200)
			} else {
				input.Intent, input.EventID = intent, "$context"
				f.key = service.WorkerMatrixEventKey(input.RoomID, input.EventID)
			}
			_, etag, err := f.h.store.Load(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			later := *input
			later.Intent, later.EventID = "message", "$later"
			_, etag, err = f.h.store.Ingest(ctx, name, f.start, etag, service.WorkerMatrixConsumer{},
				[]service.WorkerMatrixInput{*input, later}, map[string]service.WorkerMatrixRoom{
					input.RoomID: {Through: later.EventID, Gaps: []string{"gap"}},
				})
			if err != nil {
				t.Fatal(err)
			}
			check := func(wantAnchor bool) {
				t.Helper()
				r := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/runtime/matrix", nil),
					&authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alice"})
				w := httptest.NewRecorder()
				f.h.Get(w, r)
				var view struct{ State service.WorkerMatrixState }
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil || w.Header().Get("ETag") != etag {
					t.Fatalf("unexpected state: %d %s", w.Code, w.Body)
				}
				if view.State.Rooms[input.RoomID].Backfill["gap"].Before != f.key ||
					slices.Contains(view.State.Pending, f.key) != wantAnchor ||
					!slices.Contains(view.State.Pending, service.WorkerMatrixEventKey(later.RoomID, later.EventID)) {
					t.Fatalf("want anchor pending=%t and subsequent message visible, got %+v", wantAnchor, view.State)
				}
			}
			check(true) // Warm the pending cache before the receipt changes.
			if intent == "message" {
				f.expect("cancel", nil, 200)
			} else {
				view := sessionBody(t, f.native("GET", nil, "", ""))
				body := map[string]any{"instance_id": f.start.InstanceID, "process_id": f.start.ProcessID,
					"native_ref": "session/context-row", "native_digest": strings.Repeat("a", 64)}
				sessionBody(t, f.native("POST", body, view["etag"].(string), f.start.ProcessID))
			}
			check(false)
			raw, _, err := f.h.store.Load(ctx, name)
			if err != nil || !slices.Contains(raw.Pending, f.key) {
				t.Fatalf("lost durable backfill anchor: %+v %v", raw, err)
			}
		})
	}
}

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
		Client:    fake.NewClientBuilder().WithScheme(newTaskTestScheme(t)).WithObjects(worker).Build(),
		APIReader: fake.NewClientBuilder().WithScheme(newTaskTestScheme(t)).WithObjects(worker).Build(),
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
