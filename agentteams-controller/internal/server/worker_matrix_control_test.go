package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestEndedGroupControlQueuesOriginalSupplement(t *testing.T) {
	t.Run("group", func(t *testing.T) {
		const run = "7be7dc31a236472b91705e045bf3471e"
		checkQueuedSupplement(t, run, service.GroupControlEvent, map[string]any{
			"version": 1, "action": "steer", "body": "additional input",
			"targets": []any{map[string]any{"agent_id": "@alice:test", "run_id": run}},
		}, "")
	})
	t.Run("claimed without native application", func(t *testing.T) {
		const run = "7be7dc31a236472b91705e045bf3471e"
		checkQueuedSupplement(t, run, service.GroupControlEvent, map[string]any{
			"version": 1, "action": "steer", "body": "additional input",
			"targets": []any{map[string]any{"agent_id": "@alice:test", "run_id": run}},
		}, "run_ending")
	})
	t.Run("unconfirmed native application", func(t *testing.T) {
		const run = "7be7dc31a236472b91705e045bf3471e"
		checkQueuedSupplement(t, run, service.GroupControlEvent, map[string]any{
			"version": 1, "action": "steer", "body": "additional input",
			"targets": []any{map[string]any{"agent_id": "@alice:test", "run_id": run}},
		}, "run_ended")
	})
	t.Run("direct", func(t *testing.T) {
		const run = "$original"
		checkQueuedSupplement(t, run, "m.room.message", map[string]any{
			"msgtype": "m.text", "body": "additional input",
			"com.agentteams.control": map[string]any{"action": "steer", "agent_id": "@alice:test", "run_id": run},
		}, "")
	})
}

func checkQueuedSupplement(t *testing.T, run, eventType string, content map[string]any, rejectedReason string) {
	t.Helper()
	f := newMatrixExecutionFixture(t, nil)
	const room, event, sender = "!room:test", "$late", "@human:test"
	const worker = "runtime-alice"
	var alice v1beta1.Worker
	if err := f.h.deps.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "alice"}, &alice); err != nil {
		t.Fatal(err)
	}
	alice.Status.MatrixUserID = "@alice:test"
	if err := f.h.deps.Client.Update(t.Context(), &alice); err != nil {
		t.Fatal(err)
	}
	_, etag, _ := f.h.store.Load(t.Context(), worker)
	input := service.WorkerMatrixInput{RoomID: room, EventID: event, Intent: "control",
		Input: service.WorkerMatrixContent{Sender: sender, Type: eventType, Content: content}}
	key := service.WorkerMatrixEventKey(room, event)
	inbox, _, err := f.h.store.Ingest(t.Context(), worker, f.start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{input}, nil)
	if err != nil || len(inbox.GroupControls) != 1 || inbox.GroupControls[0] != key {
		t.Fatalf("supplement was not retained for recovery: %+v %v", inbox, err)
	}
	request := func(action string, handler http.HandlerFunc, fields map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		fields["action"], fields["instance_id"], fields["process_id"] = action, f.start.InstanceID, f.start.ProcessID
		body, _ := json.Marshal(fields)
		r := withCaller(httptest.NewRequest("POST", "/api/v1/runtime/matrix/", strings.NewReader(string(body))),
			&authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alice"})
		r.SetPathValue("run", run)
		r.SetPathValue("key", service.WorkerMatrixEventKey(room, event))
		r.Header.Set("X-AgentTeams-Process-ID", f.start.ProcessID)
		w := httptest.NewRecorder()
		handler(w, r)
		return w
	}
	if got := request("start", f.h.UpdateGroupRun, map[string]any{"room_id": room, "controllers": []string{sender}}); got.Code != 200 {
		t.Fatalf("start: %d %s", got.Code, got.Body)
	}
	if rejectedReason != "" {
		got := sessionBody(t, request("claim", f.h.UpdateGroupControl, map[string]any{}))
		if got["apply"] != true {
			t.Fatalf("claim: %+v", got)
		}
		got = sessionBody(t, request("finish", f.h.UpdateGroupControl, map[string]any{"status": "rejected", "reason": rejectedReason}))
		if got["status"] != "rejected" {
			t.Fatalf("finish: %+v", got)
		}
	}
	if got := request("queue_ended", f.h.UpdateGroupControl, map[string]any{"run_id": run}); got.Code != 409 {
		t.Fatalf("an active run must not queue its supplement: %d %s", got.Code, got.Body)
	}
	if got := request("end", f.h.UpdateGroupRun, map[string]any{}); got.Code != 200 {
		t.Fatalf("end: %d %s", got.Code, got.Body)
	}
	if rejectedReason == "run_ended" {
		got := sessionBody(t, request("queue_ended", f.h.UpdateGroupControl, map[string]any{"run_id": run}))
		if got["status"] != "rejected" || got["reason"] != rejectedReason {
			t.Fatalf("unconfirmed native application must not queue: %+v", got)
		}
		return
	}
	for range 2 {
		got := sessionBody(t, request("queue_ended", f.h.UpdateGroupControl, map[string]any{"run_id": run}))
		if got["apply"] != false || got["status"] != "queued" {
			t.Fatalf("queue: %+v", got)
		}
	}
	stored, err := f.h.store.Input(t.Context(), worker, key)
	if err != nil || stored.EventID != event || stored.Input.Type != eventType ||
		stored.Input.Sender != sender || stored.Input.Content["body"] != "additional input" ||
		stored.Intent != "message" || stored.Work == nil || stored.Work.Kind != "message" ||
		stored.NativeCommit != nil || len(stored.Execution) != 0 {
		t.Fatalf("queued original event without native read: %+v %v", stored, err)
	}
	_, etag, _ = f.h.store.Load(t.Context(), worker)
	state, _, err := f.h.store.Ingest(t.Context(), worker, f.start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{input}, nil)
	if err != nil || len(state.Pending) != 2 || state.Pending[1] != key {
		t.Fatalf("replaying the original event must keep one pending supplement: %+v %v", state, err)
	}
}

func TestGroupControlSettlementDoesNotReplayTheNativeAction(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	_, etag, _ := f.h.store.Load(t.Context(), "runtime-alice")
	input := service.WorkerMatrixInput{RoomID: "!room:test", EventID: "$control", Intent: "control",
		Input: service.WorkerMatrixContent{Sender: "@human:test", Type: "com.agentteams.group_control",
			Content: map[string]any{"version": 1, "action": "steer", "body": "additional input",
				"targets": []any{map[string]any{"agent_id": "@alice:test", "run_id": "run"}}}}}
	if _, _, err := f.h.store.Ingest(t.Context(), "runtime-alice", f.start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	key := service.WorkerMatrixEventKey(input.RoomID, input.EventID)
	call := func(action, status string) map[string]any {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"action": action, "status": status,
			"instance_id": f.start.InstanceID, "process_id": f.start.ProcessID})
		r := withCaller(httptest.NewRequest("POST", "/api/v1/runtime/matrix/events/"+key+"/group-control", strings.NewReader(string(body))),
			&authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alice"})
		r.SetPathValue("key", key)
		r.Header.Set("X-AgentTeams-Process-ID", f.start.ProcessID)
		w := httptest.NewRecorder()
		f.h.UpdateGroupControl(w, r)
		return sessionBody(t, w)
	}
	if call("claim", "")["apply"] != true || call("claim", "")["apply"] != false {
		t.Fatal("repeated requests must claim the native operation once")
	}
	// A replacement can settle an existing claim without applying it twice.
	_, etag, _ = f.h.store.Load(t.Context(), "runtime-alice")
	f.start.InstanceID, f.start.ProcessID = "actual/replacement", "replacement"
	if _, _, err := f.h.store.Start(t.Context(), "runtime-alice", f.start, etag); err != nil {
		t.Fatal(err)
	}
	call("finish", "accepted")
	if call("claim", "")["status"] != "accepted" {
		t.Fatal("retry must recover the durable result")
	}
	// An acknowledgement can commit while a reader still has the older
	// index. The worker must see the control until that acknowledgement.
	view, _, err := f.h.store.Load(t.Context(), "runtime-alice")
	if err != nil {
		t.Fatal(err)
	}
	f.h.filterPending(t.Context(), "runtime-alice", view)
	if len(view.Pending) != 2 || len(view.GroupControls) != 1 {
		t.Fatal("hid a control before acknowledgement")
	}
	call("ack", "")
	f.h.filterPending(t.Context(), "runtime-alice", view)
	if len(view.Pending) != 1 || view.Pending[0] != f.key || len(view.GroupControls) != 0 {
		t.Fatal("stale index replayed an acknowledged control")
	}
	state, _, err := f.h.store.Load(t.Context(), "runtime-alice")
	if err != nil || len(state.Pending) != 1 || state.Pending[0] != f.key {
		t.Fatalf("expected only the original ordinary message pending: %+v %v", state, err)
	}
}
