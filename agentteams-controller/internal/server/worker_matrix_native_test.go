package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

func TestWorkerMatrixNativeReceiptReclaimsAnOlderConsumedInput(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	ctx := t.Context()
	oldKey := f.key
	old, err := f.h.store.Input(ctx, "runtime-alice", oldKey)
	if err != nil {
		t.Fatal(err)
	}
	old.Execution = json.RawMessage(`{"state":"active","checkpoint":{"delivery":"delivered"}}`)
	legacy, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.storage.PutObject(ctx, f.objectKey(), legacy); err != nil {
		t.Fatal(err)
	}
	// Model the previous Controller's retirement behavior: the old event is
	// out of the pending index, with its accepted payload still on storage.
	state, _, err := f.h.store.Load(ctx, "runtime-alice")
	if err != nil {
		t.Fatal(err)
	}
	state.Pending = []string{}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.storage.PutObject(ctx, old.MemberPrefix+"/runtime/matrix/state.json", data); err != nil {
		t.Fatal(err)
	}
	_, etag, err := f.h.store.Load(ctx, "runtime-alice")
	if err != nil {
		t.Fatal(err)
	}
	current := service.WorkerMatrixInput{RoomID: old.RoomID, EventID: "$fresh", Intent: "message", Input: old.Input}
	if _, _, err := f.h.store.Ingest(ctx, "runtime-alice", f.start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{current}, nil); err != nil {
		t.Fatal(err)
	}
	f.key = service.WorkerMatrixEventKey(current.RoomID, current.EventID)
	view := sessionBody(t, f.native("GET", nil, "", ""))
	request := map[string]any{"instance_id": f.start.InstanceID, "process_id": f.start.ProcessID,
		"native_ref": "session/fresh", "native_digest": strings.Repeat("a", 64)}
	sessionBody(t, f.native("POST", request, view["etag"].(string), f.start.ProcessID))
	for deadline := time.Now().Add(250 * time.Millisecond); ; {
		previous, err := f.h.store.Input(ctx, "runtime-alice", oldKey)
		if err != nil {
			t.Fatal(err)
		}
		if previous.Input.Content["body"] == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("receipt did not reclaim prior consumed input")
		}
		time.Sleep(5 * time.Millisecond)
	}
	unsettled, err := f.h.store.Input(ctx, "runtime-alice", f.key)
	if err != nil || unsettled.Input.Content["body"] != current.Input.Content["body"] || unsettled.NativeCommit == nil {
		t.Fatalf("new native receipt retired uncompleted work: %+v %v", unsettled, err)
	}
}

func (f *matrixExecutionFixture) native(method string, body any, etag, process string) *httptest.ResponseRecorder {
	f.t.Helper()
	data, _ := json.Marshal(body)
	r := withCaller(httptest.NewRequest(method, "/api/v1/runtime/matrix/events/"+f.key+"/native", strings.NewReader(string(data))),
		&authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alice"})
	r.SetPathValue("key", f.key)
	r.Header.Set("If-Match", etag)
	r.Header.Set("X-AgentTeams-Process-ID", process)
	w := httptest.NewRecorder()
	if method == "GET" {
		f.h.GetNativeInput(w, r)
	} else {
		f.h.CommitNativeInput(w, r)
	}
	return w
}

func TestWorkerMatrixNativeInputIsPersistenceEvidenceNotTaskExecution(t *testing.T) {
	f := newMatrixExecutionFixture(t, &service.WorkerMatrixWork{Kind: "task", TeamID: "team", TaskID: "T"})
	view := sessionBody(t, f.native("GET", nil, "", ""))
	body := map[string]any{"instance_id": f.start.InstanceID, "process_id": f.start.ProcessID, "native_ref": "native-session", "native_digest": strings.Repeat("a", 64)}
	saved := sessionBody(t, f.native("POST", body, view["etag"].(string), f.start.ProcessID))
	if saved["current"] != true {
		t.Fatal("matching current native persistence facts were not retained")
	}
	input, _, err := f.h.store.InputSnapshot(t.Context(), "runtime-alice", f.key)
	if err != nil || input.InputState != "native_committed" || input.NativeCommit == nil || input.NativeCommit.Start != f.start || len(input.Execution) != 0 {
		t.Fatalf("native read changed Task authority or lost start binding: %+v %v", input, err)
	}
	state, _, err := f.h.store.Load(t.Context(), "runtime-alice")
	if err != nil || len(state.Pending) != 1 {
		t.Fatal("Task notification native input was mistaken for completed work")
	}
	f.replace()
	if view := sessionBody(t, f.native("GET", nil, "", "")); view["current"] != false {
		t.Fatal("source Harness native receipt proved target persistence")
	}
	if r := f.native("POST", body, saved["etag"].(string), "source-process"); r.Code != 409 {
		t.Fatalf("old native callback accepted after replacement: %d %s", r.Code, r.Body)
	}
}

func TestWorkerMatrixNativeCommitPreservesNewCheckpointAndRejectsOldETag(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	view := sessionBody(t, f.native("GET", nil, "", ""))
	f.expect("claim", nil, 200)
	f.expect("checkpoint", &taskCheckpoint{Version: 1, CompletedSteps: []string{"one"}}, 200)
	body := map[string]any{"instance_id": f.start.InstanceID, "process_id": f.start.ProcessID, "native_ref": "native-session", "native_digest": strings.Repeat("a", 64)}
	if r := f.native("POST", body, view["etag"].(string), f.start.ProcessID); r.Code != 409 {
		t.Fatalf("native callback overwrote newer checkpoint: %d %s", r.Code, r.Body)
	}
	view = sessionBody(t, f.native("GET", nil, "", ""))
	saved := sessionBody(t, f.native("POST", body, view["etag"].(string), f.start.ProcessID))
	input, _, _ := f.h.store.InputSnapshot(t.Context(), "runtime-alice", f.key)
	var execution taskExecution
	_ = json.Unmarshal(input.Execution, &execution)
	if execution.Checkpoint.Version != 1 || len(execution.Checkpoint.CompletedSteps) != 1 {
		t.Fatal("native receipt erased authoritative progress")
	}
	before, _ := f.storage.GetObject(t.Context(), f.objectKey())
	again := sessionBody(t, f.native("POST", body, saved["etag"].(string), f.start.ProcessID))
	after, _ := f.storage.GetObject(t.Context(), f.objectKey())
	if string(before) != string(after) || again["etag"] != saved["etag"] {
		t.Fatal("duplicate native acknowledgement rewrote execution evidence")
	}
}

func TestWorkerMatrixInFlightNativeFactRemainsSourceBoundAfterReplacement(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	view := sessionBody(t, f.native("GET", nil, "", ""))
	storage := &matrixExecutionCASStore{Memory: f.storage, eventKey: f.objectKey()}
	f.h.deps.OSS = storage
	storage.before = f.replace
	body := map[string]any{"instance_id": f.start.InstanceID, "process_id": f.start.ProcessID, "native_ref": "source/session/row", "native_digest": strings.Repeat("a", 64)}
	response := sessionBody(t, f.native("POST", body, view["etag"].(string), f.start.ProcessID))
	if response["current"] != false {
		t.Fatal("in-flight source persistence evidence was promoted to target state")
	}
	input, _, _ := f.h.store.InputSnapshot(t.Context(), "runtime-alice", f.key)
	if input.NativeCommit.Start.Runtime != "hermes" || len(input.Execution) != 0 {
		t.Fatal("old native input fact changed target execution authority")
	}
}

func TestWorkerMatrixNativeContextCanRetireWithoutCompletingMessageWork(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	messageKey := f.key
	_, etag, _ := f.h.store.Load(t.Context(), "runtime-alice")
	input := service.WorkerMatrixInput{RoomID: "!room:test", EventID: "$context", Intent: "context",
		Input: service.WorkerMatrixContent{Sender: "@human:test", Type: "m.room.message", Content: map[string]any{"body": "context only"}}}
	if _, _, err := f.h.store.Ingest(t.Context(), "runtime-alice", f.start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	f.key = service.WorkerMatrixEventKey(input.RoomID, input.EventID)
	view := sessionBody(t, f.native("GET", nil, "", ""))
	body := map[string]any{"instance_id": f.start.InstanceID, "process_id": f.start.ProcessID, "native_ref": "session/context-row", "native_digest": strings.Repeat("a", 64)}
	sessionBody(t, f.native("POST", body, view["etag"].(string), f.start.ProcessID))
	state, _, err := f.h.store.Load(t.Context(), "runtime-alice")
	if err != nil || len(state.Pending) != 1 || state.Pending[0] != messageKey {
		t.Fatalf("native context retired actual message execution: %+v %v", state, err)
	}
	if _, err := f.h.store.Input(t.Context(), "runtime-alice", f.key); err != nil {
		t.Fatal("retiring pending context deleted retained history")
	}
}

func TestPendingDigestRecoversWithoutAnotherNativeCallback(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	ctx := t.Context()
	const name = "runtime-alice"
	event := coordinationEvent{Kind: "assistant_digest", ID: "digest1", RoomID: "!room:test", Actor: "@alice:test", Recipient: "@alice:test"}
	row, err := f.h.store.Input(ctx, name, f.key)
	if err != nil {
		t.Fatal(err)
	}
	row.Intent = "control"
	row.Input.Content = map[string]any{"org.agentteams.coordination": matrixCoordinationPayload(event)}
	row.InputState = "native_committed"
	row.NativeCommit = &service.WorkerMatrixNativeCommit{Start: f.start, Runtime: f.start.Runtime, NativeRef: "coordination-assistant:digest1"}
	put := func(worker string, input *service.WorkerMatrixInput) {
		t.Helper()
		input.MemberPrefix = "agents/" + worker
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.storage.PutObject(ctx, input.MemberPrefix+"/runtime/matrix/events/"+f.key+".json", body); err != nil {
			t.Fatal(err)
		}
	}
	put(name, row)
	_, etag, err := f.h.store.Load(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	later := service.WorkerMatrixInput{RoomID: event.RoomID, EventID: "$later", Intent: "message",
		Input: service.WorkerMatrixContent{Sender: "@human:test", Type: "m.room.message", Content: map[string]any{"body": "continue"}}}
	_, etag, err = f.h.store.Ingest(ctx, name, f.start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{later}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := withCaller(httptest.NewRequest("GET", "/api/v1/runtime/matrix", nil), &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alice"})
	w := httptest.NewRecorder()
	f.h.Get(w, r)
	var view struct {
		State service.WorkerMatrixState `json:"state"`
	}
	laterKey := service.WorkerMatrixEventKey(event.RoomID, later.EventID)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil || len(view.State.Pending) != 1 || view.State.Pending[0] != laterKey {
		t.Errorf("stale digest blocked active Worker: %s", w.Body)
	}
	// The same Matrix event has independent receipts for each Worker.
	row.NativeCommit.NativeRef = "coordination-assistant:other"
	put("bob", row)
	other := service.WorkerMatrixState{Pending: []string{f.key}}
	f.h.filterPending(ctx, "bob", &other)
	if len(other.Pending) != 1 {
		t.Fatal("another Worker's receipt hid an unmatched event")
	}
	f.replace()
	state, next, err := f.h.store.Load(ctx, name)
	if err != nil || next == etag || len(state.Pending) != 1 || state.Pending[0] != laterKey {
		t.Fatalf("restart did not repair the durable queue: %+v %v", state, err)
	}
}

func TestPendingDigestKeepsBackfillAnchorAfterReceipt(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	ctx := t.Context()
	const name = "runtime-alice"
	event := coordinationEvent{Kind: "assistant_digest", ID: "digest1", RoomID: "!room:test", Actor: "@alice:test", Recipient: "@alice:test"}
	input := service.WorkerMatrixInput{RoomID: event.RoomID, EventID: "$digest", Intent: "control",
		Input: service.WorkerMatrixContent{Sender: event.Actor, Type: "m.room.message", Content: map[string]any{"org.agentteams.coordination": matrixCoordinationPayload(event)}}}
	f.expect("claim", nil, 200)
	f.expect("cancel", nil, 200)
	_, etag, err := f.h.store.Load(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	state, _, err := f.h.store.Ingest(ctx, name, f.start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{input},
		map[string]service.WorkerMatrixRoom{event.RoomID: {Through: input.EventID, Gaps: []string{"gap"}}})
	if err != nil {
		t.Fatal(err)
	}
	f.key = service.WorkerMatrixEventKey(input.RoomID, input.EventID)
	f.h.filterPending(ctx, name, state)
	if len(state.Pending) != 1 || state.Rooms[event.RoomID].Backfill["gap"].Before != f.key {
		t.Fatalf("missing pending anchor: %+v", state)
	}
	view := sessionBody(t, f.native("GET", nil, "", ""))
	body := map[string]any{"instance_id": f.start.InstanceID, "process_id": f.start.ProcessID,
		"native_ref": "coordination-assistant:digest1", "native_digest": strings.Repeat("a", 64)}
	sessionBody(t, f.native("POST", body, view["etag"].(string), f.start.ProcessID))
	f.replace()
	state, _, err = f.h.store.Load(ctx, name)
	if err != nil || len(state.Pending) != 1 || state.Pending[0] != f.key {
		t.Fatalf("restart removed active backfill anchor: %+v %v", state, err)
	}
	f.h.filterPending(ctx, name, state)
	if len(state.Pending) != 0 {
		t.Fatal("cached verdict dispatched an acknowledged digest")
	}
}

func TestNativeAssistantDigestRetiresOnlyMatchingInboxReceipt(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	messageKey := f.key
	_, etag, _ := f.h.store.Load(t.Context(), "runtime-alice")
	event := coordinationEvent{Kind: "assistant_digest", ID: "digest1", RoomID: "!room:test", Actor: "@alice:test", Recipient: "@alice:test"}
	input := service.WorkerMatrixInput{RoomID: event.RoomID, EventID: "$digest", Intent: "control",
		Input: service.WorkerMatrixContent{Sender: event.Actor, Type: "m.room.message", Content: map[string]any{"org.agentteams.coordination": matrixCoordinationPayload(event)}}}
	if _, _, err := f.h.store.Ingest(t.Context(), "runtime-alice", f.start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	f.key = service.WorkerMatrixEventKey(input.RoomID, input.EventID)
	for _, tc := range []struct {
		ref   string
		count int
	}{{"coordination-assistant:other", 2}, {"coordination-assistant:digest1", 1}, {"coordination-assistant:digest1", 1}} {
		view := sessionBody(t, f.native("GET", nil, "", ""))
		body := map[string]any{"instance_id": f.start.InstanceID, "process_id": f.start.ProcessID, "native_ref": tc.ref, "native_digest": strings.Repeat("a", 64)}
		sessionBody(t, f.native("POST", body, view["etag"].(string), f.start.ProcessID))
		state, _, err := f.h.store.Load(t.Context(), "runtime-alice")
		if err != nil || len(state.Pending) != tc.count || state.Pending[0] != messageKey {
			t.Fatalf("%s pending=%v err=%v", tc.ref, state.Pending, err)
		}
	}
}
