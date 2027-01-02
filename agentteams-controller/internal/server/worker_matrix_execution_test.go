package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type matrixExecutionFixture struct {
	team    string
	t       *testing.T
	h       *WorkerMatrixHandler
	storage *ossfake.Memory
	start   service.WorkerStart
	key     string
}

func newMatrixExecutionFixture(t *testing.T, work *service.WorkerMatrixWork) *matrixExecutionFixture {
	t.Helper()
	storage := ossfake.NewMemory()
	worker := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default"}, Spec: v1beta1.WorkerSpec{WorkerName: "runtime-alice"}}
	deps := ServerDeps{Namespace: "default", OSS: storage, Client: fake.NewClientBuilder().WithScheme(newTaskTestScheme(t)).WithObjects(worker).Build()}
	f := &matrixExecutionFixture{t: t, storage: storage, start: service.WorkerStart{InstanceID: "actual/source/start", ProcessID: "source-process", Runtime: "hermes"}, key: service.WorkerMatrixEventKey("!room:test", "$input")}
	recovery := NewTaskRecoveryHandler(nil, deps)
	recovery.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return f.start.InstanceID, f.start.Runtime, nil
	}
	f.h = NewWorkerMatrixHandler(deps, recovery)
	_, etag, err := f.h.store.Start(t.Context(), "runtime-alice", f.start, "")
	if err != nil {
		t.Fatal(err)
	}
	input := service.WorkerMatrixInput{RoomID: "!room:test", EventID: "$input", Intent: "message", Work: work,
		Input: service.WorkerMatrixContent{Sender: "@human:test", Type: "m.room.message", Content: map[string]any{"body": "complete the remaining work"}}}
	if _, _, err := f.h.store.Ingest(t.Context(), "runtime-alice", f.start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *matrixExecutionFixture) objectKey() string {
	return "agents/runtime-alice/runtime/matrix/events/" + f.key + ".json"
}

func (f *matrixExecutionFixture) call(action string, cp *taskCheckpoint) *httptest.ResponseRecorder {
	f.t.Helper()
	input, etag, err := f.h.store.InputSnapshot(f.t.Context(), "runtime-alice", f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	var execution taskExecution
	if len(input.Execution) != 0 {
		if err := json.Unmarshal(input.Execution, &execution); err != nil {
			f.t.Fatal(err)
		}
	}
	body, _ := json.Marshal(map[string]any{"action": action, "instance_id": f.start.InstanceID, "process_id": f.start.ProcessID, "generation": execution.Generation, "checkpoint": cp})
	r := withCaller(httptest.NewRequest(http.MethodPost, "/api/v1/runtime/matrix/events/"+f.key+"/execution", strings.NewReader(string(body))), &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alice", Team: f.team})
	r.SetPathValue("key", f.key)
	r.Header.Set("X-AgentTeams-Process-ID", f.start.ProcessID)
	r.Header.Set("If-Match", etag)
	w := httptest.NewRecorder()
	f.h.UpdateExecution(w, r)
	return w
}

func (f *matrixExecutionFixture) expect(action string, cp *taskCheckpoint, code int) map[string]json.RawMessage {
	f.t.Helper()
	r := f.call(action, cp)
	if r.Code != code {
		f.t.Fatalf("%s: got %d, want %d: %s", action, r.Code, code, r.Body)
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(r.Body.Bytes(), &result); err != nil {
		f.t.Fatal(err)
	}
	return result
}

func (f *matrixExecutionFixture) replace() {
	f.t.Helper()
	_, etag, err := f.h.store.Load(f.t.Context(), "runtime-alice")
	if err != nil {
		f.t.Fatal(err)
	}
	f.start = service.WorkerStart{InstanceID: "actual/target/start", ProcessID: "target-process", Runtime: "qwenpaw"}
	if _, _, err := f.h.store.Start(f.t.Context(), "runtime-alice", f.start, etag); err != nil {
		f.t.Fatal(err)
	}
}

func (f *matrixExecutionFixture) artifact(name, content string) taskArtifact {
	f.t.Helper()
	data := []byte(content)
	sum := sha256.Sum256(data)
	artifact := taskArtifact{Key: "agents/runtime-alice/runtime/matrix/results/" + name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}
	if err := f.storage.PutObject(f.t.Context(), artifact.Key, data); err != nil {
		f.t.Fatal(err)
	}
	return artifact
}

func TestMessageToolCheckpointIO(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	counts := &hookReads{mcLikeOSS: &mcLikeOSS{Memory: f.storage}}
	f.h.deps.OSS = counts
	f.expect("claim", nil, 200)
	cp := &taskCheckpoint{}
	for i := 0; i < 8; i++ {
		id := "tools:" + strconv.Itoa(i)
		cp.Version++
		cp.Operation = &taskOperation{ID: id, State: "started", Evidence: "[]"}
		f.expect("checkpoint", cp, 200)
		data := "tool return " + id
		digest := sha256.Sum256([]byte(data))
		a := f.artifact(f.key+"/"+hex.EncodeToString(digest[:])+".txt", data)
		cp.Version++
		cp.Artifacts = append(cp.Artifacts, a)
		cp.CompletedSteps = append(cp.CompletedSteps, id)
		cp.Operation = &taskOperation{ID: id, State: "verified", Evidence: a.Key}
		f.expect("checkpoint", cp, 200)
	}
	if n := counts.receipts.Load(); n != 8 {
		t.Fatalf("8 message tools read %d receipts, want 8", n)
	}
	// A delivery can include output attachments in the same namespace.
	// Revalidate them and never use the history shortcut for a missing file.
	reply := f.artifact(f.key+"/reply.txt", "final result")
	cp.Version++
	cp.Result, cp.Delivery, cp.ReplyTxn = &reply, "pending", "stable"
	if err := f.storage.DeleteObject(t.Context(), cp.Artifacts[0].Key); err != nil {
		t.Fatal(err)
	}
	f.expect("checkpoint", cp, 409)
	f.artifact(f.key+"/"+cp.Artifacts[0].SHA256+".txt", "tool return tools:0")
	f.expect("checkpoint", cp, 200)
}

func TestMatrixMessageSavedResultResumesDeliveryInsteadOfInference(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	f.expect("claim", nil, 200)
	result := f.artifact("reply.txt", "saved final answer")
	cp := &taskCheckpoint{Version: 1, CompletedSteps: []string{"one"}, RemainingSteps: []string{}, Result: &result, Delivery: "pending", ReplyTxn: "stable-message-reply"}
	f.expect("checkpoint", cp, 200)
	f.replace()
	response := f.expect("claim", nil, 200)
	var execution taskExecution
	if err := json.Unmarshal(response["execution"], &execution); err != nil {
		t.Fatal(err)
	}
	if string(response["recovery"]) != `"deliver"` || string(response["saved_result"]) != `"saved final answer"` || execution.Generation != 2 || execution.Checkpoint.ReplyTxn != "stable-message-reply" {
		t.Fatalf("saved work was not retained across Harness replacement: %s", response)
	}
	cp.Version = 2
	cp.Delivery, cp.ReplyEvent = "delivered", "$one-canonical-reply"
	f.expect("checkpoint", cp, 200)
	if response := f.expect("claim", nil, 200); string(response["recovery"]) != `"done"` {
		t.Fatalf("delivered message restarted: %s", response)
	}
	state, _, err := f.h.store.Load(t.Context(), "runtime-alice")
	if err != nil || len(state.Pending) != 0 {
		t.Fatalf("delivered input remains actionable: %+v %v", state, err)
	}
}

func TestMatrixMessageReclaimsOnlyItsOwnDeliveredResult(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	f.expect("claim", nil, 200)
	this := f.artifact(f.key+"/reply.txt", "same reply")
	other := f.artifact(service.WorkerMatrixEventKey("!room:test", "$other")+"/reply.txt", "same reply")
	legacy := f.artifact("shared.txt", "same reply")
	cp := &taskCheckpoint{Version: 1, Result: &other, Delivery: "pending", ReplyTxn: "stable-message-reply"}
	f.expect("checkpoint", cp, 409)
	cp.Result = &this
	f.expect("checkpoint", cp, 200)
	if err := f.storage.Stat(t.Context(), this.Key); err != nil {
		t.Fatal("pending result was removed:", err)
	}
	cp.Version = 2
	cp.Delivery, cp.ReplyEvent = "delivered", "$final"
	f.expect("checkpoint", cp, 200)
	if err := f.storage.Stat(t.Context(), this.Key); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("delivered result still retained:", err)
	}
	for _, artifact := range []taskArtifact{other, legacy} {
		if err := f.storage.Stat(t.Context(), artifact.Key); err != nil {
			t.Fatalf("unrelated result removed: %s: %v", artifact.Key, err)
		}
	}
}

func TestMatrixMessageStopsAfterThreeRetriesAndDeliversFailureOnce(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	for i := 0; i < 4; i++ {
		if response := f.expect("claim", nil, 200); string(response["recovery"]) != `"resume"` {
			t.Fatalf("attempt %d did not begin: %s", i+1, response)
		}
	}
	f.replace()
	response := f.expect("claim", nil, 200)
	var failed taskExecution
	if err := json.Unmarshal(response["execution"], &failed); err != nil {
		t.Fatal(err)
	}
	if string(response["recovery"]) != `"deliver"` || !strings.Contains(string(response["saved_result"]), "处理失败") {
		t.Fatalf("fifth claim resumed inference after three retries: %s", response)
	}
	if !strings.Contains(string(response["saved_result"]), "$input") || !strings.Contains(string(response["saved_result"]), "MESSAGE_REPLAY") {
		t.Fatalf("failure reply omitted the source event or reason: %s", response["saved_result"])
	}
	again := f.expect("claim", nil, 200)
	if string(again["execution"]) != string(response["execution"]) {
		t.Fatalf("delivery retry replaced the failure receipt: %s", again)
	}
	cp := failed.Checkpoint
	cp.Version++
	cp.Delivery, cp.ReplyEvent = "delivered", "$failed-once"
	f.expect("checkpoint", cp, 200)
	if response := f.expect("claim", nil, 200); string(response["recovery"]) != `"done"` {
		t.Fatalf("terminal failure was requeued: %s", response)
	} else if !strings.Contains(string(response["execution"]), `"failure_reason":"MESSAGE_REPLAY"`) {
		t.Fatalf("failure diagnosis lost after delivery: %s", response["execution"])
	}
}

func TestMatrixLeaderIntakeExhaustionClosesWithoutReply(t *testing.T) {
	f := newMatrixExecutionFixture(t, &service.WorkerMatrixWork{Kind: "message", LeaderIntake: true})
	for i := 0; i <= maxMatrixExecutionRetries; i++ {
		if response := f.expect("claim", nil, 200); string(response["recovery"]) != `"resume"` {
			t.Fatalf("attempt %d did not begin: %s", i+1, response)
		}
	}
	f.replace()
	for i := 0; i < 2; i++ {
		response := f.expect("claim", nil, 200)
		if string(response["recovery"]) != `"done"` || strings.Contains(string(response["saved_result"]), "处理失败") {
			t.Fatalf("exhausted triage advertised a public reply: %s", response)
		}
	}
	state, _, err := f.h.store.Load(t.Context(), "runtime-alice")
	if err != nil || len(state.Pending) != 0 {
		t.Fatalf("exhausted triage is still pending: %+v %v", state, err)
	}
}

func TestMatrixMessageUnknownEffectRequiresVerificationAfterReplacement(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	f.expect("claim", nil, 200)
	cp := &taskCheckpoint{Version: 1, RemainingSteps: []string{"one"}, Operation: &taskOperation{ID: "external-operation", State: "started"}}
	f.expect("checkpoint", cp, 200)
	f.replace()
	response := f.expect("claim", nil, 200)
	if string(response["recovery"]) != `"verify"` {
		t.Fatalf("unknown operation entered normal inference: %s", response)
	}
	cp.Version = 2
	cp.Operation = &taskOperation{ID: "blind-new-operation", State: "started"}
	f.expect("checkpoint", cp, 409)
	artifact := f.artifact("effect.txt", "external operation executed once")
	cp.Operation = &taskOperation{ID: "external-operation", State: "verified", Evidence: "external receipt and digest"}
	cp.Artifacts = []taskArtifact{artifact}
	cp.CompletedSteps, cp.RemainingSteps = []string{"one"}, []string{}
	if response := f.expect("checkpoint", cp, 200); string(response["recovery"]) != `"resume"` {
		t.Fatalf("verified work did not become resumable: %s", response)
	}
}

func TestMatrixMessageRejectsUnpersistedResultsAndTaskAuthorityCopies(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	f.expect("claim", nil, 200)
	result := taskArtifact{Key: "agents/runtime-alice/runtime/matrix/results/missing", SHA256: strings.Repeat("0", 64), Size: 10}
	f.expect("checkpoint", &taskCheckpoint{Version: 1, Result: &result, Delivery: "pending", ReplyTxn: "stable"}, 409)
	other := newMatrixExecutionFixture(t, &service.WorkerMatrixWork{Kind: "task", TeamID: "team", TaskID: "T"})
	other.expect("claim", nil, 409)
	input, err := other.h.store.Input(t.Context(), "runtime-alice", other.key)
	if err != nil || len(input.Execution) != 0 {
		t.Fatalf("Task execution was duplicated in the Worker ledger: %+v %v", input, err)
	}
}

func TestMatrixMessageCancellationCannotBeOverwrittenByLateReply(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	f.expect("claim", nil, 200)
	f.expect("cancel", nil, 200)
	result := f.artifact("late.txt", "late native final callback")
	f.expect("checkpoint", &taskCheckpoint{Version: 1, Result: &result, Delivery: "pending", ReplyTxn: "late"}, 409)
	if response := f.expect("claim", nil, 200); string(response["recovery"]) != `"done"` {
		t.Fatalf("cancelled message resumed: %s", response)
	}
	if err := f.h.store.ReclaimHistory(t.Context(), "runtime-alice", f.start); err != nil {
		t.Fatal(err)
	}
	row, err := f.h.store.Input(t.Context(), "runtime-alice", f.key)
	if err != nil || row.Input.Content["body"] != "complete the remaining work" || row.EventID != "$input" {
		t.Fatalf("cancellation before native persistence lost its input: %+v %v", row, err)
	}
}

func TestMatrixMessageRejectsOldProcessAndOldExecutionGeneration(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	f.expect("claim", nil, 200)
	old := f.start
	f.replace()
	f.expect("claim", nil, 200)
	for _, change := range []string{"old-process", "old-generation"} {
		_, etag, err := f.h.store.InputSnapshot(t.Context(), "runtime-alice", f.key)
		if err != nil {
			t.Fatal(err)
		}
		process := f.start.ProcessID
		if change == "old-process" {
			process = old.ProcessID
		}
		body, _ := json.Marshal(map[string]any{"action": "checkpoint", "instance_id": f.start.InstanceID, "process_id": process, "generation": 1, "checkpoint": &taskCheckpoint{Version: 1}})
		r := withCaller(httptest.NewRequest(http.MethodPost, "/api/v1/runtime/matrix/events/"+f.key+"/execution", strings.NewReader(string(body))), &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alice"})
		r.SetPathValue("key", f.key)
		r.Header.Set("If-Match", etag)
		r.Header.Set("X-AgentTeams-Process-ID", process)
		w := httptest.NewRecorder()
		f.h.UpdateExecution(w, r)
		if w.Code != 409 {
			t.Fatalf("%s callback was admitted: %d %s", change, w.Code, w.Body)
		}
	}
}

type matrixExecutionCASStore struct {
	*ossfake.Memory
	eventKey string
	before   func()
}

func (s *matrixExecutionCASStore) PutObjectIfMatchStrict(ctx context.Context, key string, data []byte, etag string) error {
	if key == s.eventKey && s.before != nil {
		callback := s.before
		s.before = nil
		callback()
	}
	return s.Memory.PutObjectIfMatchStrict(ctx, key, data, etag)
}

func TestMatrixMessageInFlightCheckpointCannotUndoCancellation(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	f.expect("claim", nil, 200)
	storage := &matrixExecutionCASStore{Memory: f.storage, eventKey: f.objectKey()}
	f.h.deps.OSS = storage
	storage.before = func() { f.expect("cancel", nil, 200) }
	f.expect("checkpoint", &taskCheckpoint{Version: 1, CompletedSteps: []string{"late"}}, 409)
	input, err := f.h.store.Input(t.Context(), "runtime-alice", f.key)
	if err != nil {
		t.Fatal(err)
	}
	var execution taskExecution
	if err := json.Unmarshal(input.Execution, &execution); err != nil {
		t.Fatal(err)
	}
	if execution.State != "cancelled" || execution.Checkpoint != nil {
		t.Fatalf("late checkpoint overwrote cancellation: %+v", execution)
	}
}

func TestMatrixMessageSavedResultCannotHideNewWorkInDeliveryAck(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	f.expect("claim", nil, 200)
	result := f.artifact("final.txt", "saved answer")
	cp := &taskCheckpoint{Version: 1, CompletedSteps: []string{"one"}, Result: &result, Delivery: "pending", ReplyTxn: "stable"}
	f.expect("checkpoint", cp, 200)
	cp.Version, cp.Delivery, cp.ReplyEvent = 2, "delivered", "$reply"
	cp.CompletedSteps = []string{"one", "unexpected-new-work"}
	f.expect("checkpoint", cp, 409)
	cp.CompletedSteps = []string{"one"}
	f.expect("checkpoint", cp, 200)
}

func TestMatrixMessageGapBlocksInferenceButAllowsSavedResultDelivery(t *testing.T) {
	for _, recovery := range []string{"backfill", "deliver", "verify"} {
		f := newMatrixExecutionFixture(t, nil)
		switch recovery {
		case "deliver":
			f.expect("claim", nil, 200)
			result := f.artifact("reply.txt", "already executed answer")
			f.expect("checkpoint", &taskCheckpoint{Version: 1, Result: &result, Delivery: "pending", ReplyTxn: "same-txn"}, 200)
		case "verify":
			f.expect("claim", nil, 200)
			f.expect("checkpoint", &taskCheckpoint{Version: 1, RemainingSteps: []string{"one"},
				Operation: &taskOperation{ID: "external-effect", State: "started"}}, 200)
			f.replace()
		}
		_, etag, err := f.h.store.Load(t.Context(), "runtime-alice")
		if err != nil {
			t.Fatal(err)
		}
		_, etag, err = f.h.store.Ingest(t.Context(), "runtime-alice", f.start, etag, service.WorkerMatrixConsumer{}, nil,
			map[string]service.WorkerMatrixRoom{"!room:test": {Through: "$input"}})
		if err != nil {
			t.Fatal(err)
		}
		newInput := service.WorkerMatrixInput{RoomID: "!room:test", EventID: "$new", Intent: "context",
			Input: service.WorkerMatrixContent{Sender: "@human:test", Type: "m.room.message", Content: map[string]any{"body": "later context"}}}
		_, _, err = f.h.store.Ingest(t.Context(), "runtime-alice", f.start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{newInput},
			map[string]service.WorkerMatrixRoom{"!room:test": {Through: "$new", Gaps: []string{"limited-gap"}}})
		if err != nil {
			t.Fatal(err)
		}
		if recovery == "backfill" {
			f.expect("claim", nil, 409)
		} else if response := f.expect("claim", nil, 200); string(response["recovery"]) != strconv.Quote(recovery) {
			t.Fatalf("active gap changed fenced recovery mode: %s", response["recovery"])
		}
		r := withCaller(httptest.NewRequest("GET", "/unused", nil), &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alice"})
		r.SetPathValue("key", f.key)
		w := httptest.NewRecorder()
		f.h.GetExecution(w, r)
		var response struct {
			Recovery string `json:"recovery"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Recovery != recovery {
			t.Fatalf("room-aware admission: %d %s", w.Code, w.Body)
		}
		state, etag, err := f.h.store.Load(t.Context(), "runtime-alice")
		if err != nil {
			t.Fatal(err)
		}
		state, _, err = f.h.store.Backfill(t.Context(), "runtime-alice", f.start, etag,
			service.WorkerMatrixBackfill{RoomID: "!room:test", GapID: "limited-gap", FromToken: "limited-gap", Scanned: new(0)})
		if err != nil || state.Rooms["!room:test"].BlocksDispatch() || len(state.Rooms["!room:test"].Gaps) != 1 {
			t.Fatalf("expected degraded, retained gap: %+v %v", state, err)
		}
		mode := strconv.Quote(recovery)
		if recovery == "backfill" {
			mode = `"resume"`
		}
		if response := f.expect("claim", nil, 200); string(response["recovery"]) != mode {
			t.Fatalf("degraded gap produced recovery %s instead of %s", response["recovery"], mode)
		}
	}
}

func TestMatrixMessageLegacyNativeCommitNeedsVerificationBeforeExecution(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	input, _, err := f.h.store.InputSnapshot(t.Context(), "runtime-alice", f.key)
	if err != nil {
		t.Fatal(err)
	}
	input.NativeCommit = &service.WorkerMatrixNativeCommit{Start: f.start, Runtime: f.start.Runtime, NativeRef: "actual-old-session", NativeDigest: strings.Repeat("a", 64)}
	input.InputState = "native_committed"
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.storage.PutObject(t.Context(), f.objectKey(), body); err != nil {
		t.Fatal(err)
	}
	f.replace()
	claimed := f.expect("claim", nil, 200)
	var execution taskExecution
	if err := json.Unmarshal(claimed["execution"], &execution); err != nil {
		t.Fatal(err)
	}
	if string(claimed["recovery"]) != `"verify"` || execution.Checkpoint == nil || !unresolvedOperation(execution.Checkpoint) {
		t.Fatalf("old native receipt permitted a fresh execution: %s", claimed["execution"])
	}
	f.expect("release", &taskCheckpoint{Version: 2}, 409)
}

func TestSavedReplyDeviceBindingIsImmutableAndExclusive(t *testing.T) {
	ready := &matrixReplyAttempt{State: "ready"}
	a := &matrixReplyAttempt{State: "sending", User: "@worker:test", Device: "A"}
	b := &matrixReplyAttempt{State: "sending", User: "@worker:test", Device: "B"}
	old := taskCheckpoint{Version: 2, Delivery: "pending", ReplyTxn: "txn", ReplyAttempt: ready}
	bound := old
	bound.Version++
	bound.ReplyAttempt = a
	if !savedReplyUpdateOnly(&old, &bound) {
		t.Fatal("could not bind unsent result")
	}
	for _, change := range []func(*taskCheckpoint){
		func(cp *taskCheckpoint) { cp.ReplyAttempt = b },
		func(cp *taskCheckpoint) { cp.ReplyAttempt = ready },
		func(cp *taskCheckpoint) { cp.ReplyAttempt = nil },
		func(cp *taskCheckpoint) { cp.CompletedSteps = []string{"extra"} },
	} {
		next := bound
		change(&next)
		if savedReplyUpdateOnly(&bound, &next) {
			t.Fatalf("saved result admitted another send scope: %+v", next)
		}
	}
	done := bound
	done.Version++
	done.Delivery, done.ReplyEvent = "delivered", "$actual"
	if !savedReplyUpdateOnly(&bound, &done) || savedReplyUpdateOnly(&old, &done) {
		t.Fatal("ACK bypassed its original binding")
	}
	req := httptest.NewRequest("GET", "/", nil)
	if canClaimSavedReply(req, &bound) {
		t.Fatal("legacy sender claimed device-bound reply")
	}
	req.Header.Set("X-AgentTeams-Reply-Scope", "device-v1")
	if !canClaimSavedReply(req, &bound) {
		t.Fatal("capable sender could not recover bound reply")
	}
	old.ReplyAttempt = nil
	if !canClaimSavedReply(httptest.NewRequest("GET", "/", nil), &old) {
		t.Fatal("legacy record became unreadable")
	}
}

func TestMatrixQuietCompletionRetainsResultWithoutPublishingAReply(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	f.expect("claim", nil, 200)
	f.expect("complete", nil, 409)
	result := f.artifact("receipt.txt", "verified planning fact")
	cp := &taskCheckpoint{Version: 1, Result: &result, Delivery: "pending", ReplyTxn: "not-sent", ReplyAttempt: &matrixReplyAttempt{State: "ready"}}
	f.expect("checkpoint", cp, 200)
	response := f.expect("complete", nil, 200)
	var execution taskExecution
	_ = json.Unmarshal(response["execution"], &execution)
	if string(response["recovery"]) != `"done"` || execution.State != "completed" || execution.Checkpoint.Result.SHA256 != result.SHA256 || execution.Checkpoint.ReplyEvent != "" {
		t.Fatalf("quiet completion lost the durable fact or invented a public message: %s", response)
	}
	f.replace()
	if response := f.expect("claim", nil, 200); string(response["recovery"]) != `"done"` {
		t.Fatalf("quiet completion repeated inference: %s", response)
	}
}

func TestMatrixTaskSupplementClaimBeforeNativeCommitCanRetire(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	f.expect("claim", nil, 200)
	input, _, err := f.h.store.InputSnapshot(t.Context(), "runtime-alice", f.key)
	if err != nil {
		t.Fatal(err)
	}
	input.NativeCommit = &service.WorkerMatrixNativeCommit{Start: f.start, Runtime: f.start.Runtime, NativeRef: "actual-task-session", NativeDigest: strings.Repeat("a", 64)}
	input.InputState = "native_committed"
	body, _ := json.Marshal(input)
	if err := f.storage.PutObject(t.Context(), f.objectKey(), body); err != nil {
		t.Fatal(err)
	}
	claimed := f.expect("claim", nil, 200)
	if string(claimed["recovery"]) != `"resume"` {
		t.Fatalf("admitted supplement became legacy unknown: %s", claimed["execution"])
	}
	f.expect("cancel", nil, 200)
	f.expect("claim", nil, 200)
}

func TestMatrixRecoveryErrorBudget(t *testing.T) {
	for _, stage := range []string{"before_claim", "saved_reply"} {
		t.Run(stage, func(t *testing.T) {
			f := newMatrixExecutionFixture(t, nil)
			var result taskArtifact
			if stage == "saved_reply" {
				f.expect("claim", nil, 200)
				result = f.artifact("saved.txt", "saved answer")
				f.expect("checkpoint", &taskCheckpoint{Version: 1, Result: &result, Delivery: "pending", ReplyTxn: "stable"}, 200)
			}
			for i := 0; i <= maxMatrixExecutionRetries; i++ {
				if i == 2 {
					f.replace()
				}
				response := f.expect("recovery_failed", nil, 200)
				var execution taskExecution
				if err := json.Unmarshal(response["execution"], &execution); err != nil {
					t.Fatal(err)
				}
				if execution.RecoveryFailures != i+1 || (execution.State == "failed") != (i == maxMatrixExecutionRetries) {
					t.Fatalf("attempt %d: %s", i+1, response)
				}
			}
			if got := f.expect("claim", nil, 200); string(got["recovery"]) != `"done"` {
				t.Fatalf("failed message reopened: %s", got)
			} else if !strings.Contains(string(got["execution"]), `"failure_reason":"DISPATCH_FAILED"`) {
				t.Fatalf("dispatch failure reason lost: %s", got["execution"])
			}
			state, _, err := f.h.store.Load(t.Context(), "runtime-alice")
			if err != nil || len(state.Pending) != 0 {
				t.Fatalf("blocked pending queue: %+v %v", state, err)
			}
			if stage == "saved_reply" {
				if b, err := f.storage.GetObject(t.Context(), result.Key); err != nil || string(b) != "saved answer" {
					t.Fatal("lost undelivered answer")
				}
			}
		})
	}
}

func TestMatrixRecoveryFailureCannotConsumeUnknownTool(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	f.expect("claim", nil, 200)
	f.expect("checkpoint", &taskCheckpoint{Version: 1, Operation: &taskOperation{ID: "side-effect", State: "started"}}, 200)
	f.expect("recovery_failed", nil, 409)
	if got := f.expect("claim", nil, 200); string(got["recovery"]) != `"verify"` {
		t.Fatalf("unknown action replayed: %s", got)
	}
}
