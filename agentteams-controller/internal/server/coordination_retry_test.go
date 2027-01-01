package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

func pendingReview(t *testing.T) (*CoordinationHandler, *ossfake.Memory, coordinationDelivery) {
	t.Helper()
	h, store := coordinationFixture(t)
	putTaskRecord(store, "teams/alpha/shared/tasks/main/meta.json", map[string]any{
		"task_id": "main", "task_kind": "main", "team_id": "alpha", "status": "in_progress",
		"task_plan": map[string]any{"id": "plan"}, "room_id": "!task:test",
		"tasks": []any{map[string]any{"task_id": "t1", "status": "submitted"}},
	})
	putTaskRecord(store, "teams/alpha/shared/tasks/t1/meta.json", map[string]any{
		"task_id": "t1", "main_task_id": "main", "status": "submitted",
		"assigned_to": "@worker:test", "submission_id": "submission-1",
	})
	event, err := h.resolve(t.Context(), coordinationEvent{Kind: "task_submitted", MainTaskID: "main",
		TaskID: "t1", SubmissionID: "submission-1"},
		&authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "worker-cr", Team: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	return h, store, coordinationDelivery{Event: event, Transport: "matrix", Status: "running",
		NativeID: "matrix:$review", MatrixEventID: "$review"}
}

func TestCoordinationPhaseCallbackIsScopedAndRetryIsDurable(t *testing.T) {
	h, store, delivery := pendingReview(t)
	start := service.WorkerStart{InstanceID: "instance", ProcessID: "process", Runtime: "qwenpaw"}
	matrixStore := service.WorkerMatrixStore{Storage: store}
	if _, _, err := matrixStore.Start(t.Context(), "lead-runtime", start, ""); err != nil {
		t.Fatal(err)
	}
	key := coordinationPending + delivery.Event.ID + ".json"
	put := func() { b, _ := json.Marshal(delivery); _ = store.PutObject(t.Context(), key, b) }
	put()
	call := func(action, native, process, actor string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"action": action, "native_event_id": native, "process_id": process})
		r := httptest.NewRequest(http.MethodPost, "/phase", strings.NewReader(string(body)))
		r.SetPathValue("id", delivery.Event.ID)
		r.Header.Set("X-AgentTeams-Process-ID", process)
		w := httptest.NewRecorder()
		h.NativePhase(w, withCaller(r, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: actor, Team: "alpha"}))
		return w
	}
	for _, request := range []struct {
		native, process, actor string
		status                 int
	}{
		{"$review", "process", "worker-cr", 403},
		{"$foreign", "process", "lead-cr", 409},
		{"$review", "stale", "lead-cr", 409},
	} {
		if w := call("begin", request.native, request.process, request.actor); w.Code != request.status {
			t.Fatalf("scope check %d: %s", w.Code, w.Body.String())
		}
	}
	if w := call("begin", "$review", "process", "lead-cr"); w.Code != 200 {
		t.Fatalf("begin %d: %s", w.Code, w.Body.String())
	}
	if w := call("retry", "$review", "process", "lead-cr"); w.Code != 200 {
		t.Fatalf("retry %d: %s", w.Code, w.Body.String())
	}
	b, _ := store.GetObject(t.Context(), key)
	delivery = coordinationDelivery{}
	if json.Unmarshal(b, &delivery) != nil || delivery.Replays != 1 || delivery.NativeStart != nil || delivery.NativeID != "" {
		t.Fatal("retry intent was not saved independently of the native process")
	}
	if w := call("retry", "$review", "process", "lead-cr"); w.Code != 200 {
		t.Fatalf("lost callback response %d: %s", w.Code, w.Body.String())
	}
	b, _ = store.GetObject(t.Context(), key)
	_ = json.Unmarshal(b, &delivery)
	if delivery.Replays != 1 {
		t.Fatal("duplicate callback created another delivery attempt")
	}
	delivery.Replays = maxMatrixExecutionRetries
	delivery.NativeID, delivery.MatrixEventID, delivery.Status = "matrix:$last", "$last", "running"
	put()
	if w := call("retry", "$last", "process", "lead-cr"); w.Code != 200 || !strings.Contains(w.Body.String(), `"failed":true`) {
		t.Fatalf("retry exhaustion was not reported: %d %s", w.Code, w.Body.String())
	}
	b, _ = store.GetObject(t.Context(), key)
	_ = json.Unmarshal(b, &delivery)
	if delivery.Status != "failed" || delivery.Replays != maxMatrixExecutionRetries || delivery.NativeID != "matrix:$last" {
		t.Fatalf("exhausted phase remained eligible for inference: %+v", delivery)
	}
	if w := call("begin", "$last", "process", "lead-cr"); w.Code != 200 || !strings.Contains(w.Body.String(), `"active":false`) {
		t.Fatalf("an exhausted phase admitted a new turn: %d %s", w.Code, w.Body.String())
	}
	var projected int
	h.projectEvent = func(_ context.Context, _ coordinationEvent, _, _, room, txn, body string) (string, error) {
		projected++
		if room != "!task:test" || txn != delivery.Event.ID+"-failure" || !strings.Contains(body, "已停止重试") {
			t.Errorf("unexpected terminal notice: room=%s txn=%s body=%s", room, txn, body)
		}
		return "$failure", nil
	}
	h.step(t.Context(), key)
	h.step(t.Context(), key)
	if projected != 1 {
		t.Fatalf("terminal notice projected %d times", projected)
	}
}

func TestCoordinationRegisteredStartReplacementRecoversWithoutEndCallback(t *testing.T) {
	h, store, delivery := pendingReview(t)
	old := service.WorkerStart{InstanceID: "old", ProcessID: "old-process", Runtime: "qwenpaw"}
	delivery.NativeStart = &old
	matrixStore := service.WorkerMatrixStore{Storage: store}
	_, etag, err := matrixStore.Start(t.Context(), "lead-runtime", old, "")
	if err != nil {
		t.Fatal(err)
	}
	if queued, err := h.recoverChangedNativeStart(t.Context(), &delivery); err != nil || queued {
		t.Fatal("a live registered start was replayed")
	}
	next := service.WorkerStart{InstanceID: "new", ProcessID: "new-process", Runtime: "qwenpaw"}
	if _, _, err := matrixStore.Start(t.Context(), "lead-runtime", next, etag); err != nil {
		t.Fatal(err)
	}
	if queued, err := h.recoverChangedNativeStart(t.Context(), &delivery); err != nil || !queued || delivery.Replays != 1 {
		t.Fatalf("lost end callback left phase stuck: %+v %v", delivery, err)
	}
	delivery.Replays = maxMatrixExecutionRetries
	delivery.Status, delivery.NativeID, delivery.NativeStart = "running", "matrix:$last", &old
	if handled, err := h.recoverChangedNativeStart(t.Context(), &delivery); err != nil || !handled || delivery.Status != "failed" {
		t.Fatalf("a replacement bypassed the retry limit: %+v %v", delivery, err)
	}
}

func TestCoordinationRetryRetainsExactTaskAndCandidate(t *testing.T) {
	h, store, delivery := pendingReview(t)
	before, _ := store.GetObject(t.Context(), "teams/alpha/shared/tasks/t1/meta.json")
	identity, session := delivery.Event.ID, coordinationSession(delivery.Event)
	queued, err := h.retryAfterNativeFailure(t.Context(), &delivery, "matrix:$review")
	if err != nil || !queued || delivery.NativeID != "" || delivery.Status != "queued" || delivery.Replays != 1 {
		t.Fatalf("no durable-phase retry: %+v %v", delivery, err)
	}
	if delivery.Event.ID != identity || coordinationSession(delivery.Event) != session || delivery.Event.SubmissionID != "submission-1" {
		t.Fatal("retry changed logical work identity")
	}
	after, _ := store.GetObject(context.Background(), "teams/alpha/shared/tasks/t1/meta.json")
	if string(before) != string(after) {
		t.Fatal("retry changed business state")
	}
	delivery.NativeID = "matrix:$retry"
	queued, err = h.retryAfterNativeFailure(t.Context(), &delivery, "matrix:$review")
	if err != nil || !queued || delivery.Replays != 1 || delivery.NativeID != "matrix:$retry" {
		t.Fatal("duplicate completion callback restarted a newer attempt")
	}
}

func TestCoordinationRetryDoesNotReplayCommittedOrChangedCandidate(t *testing.T) {
	for _, state := range []string{"completed", "cancelled", "revision"} {
		t.Run(state, func(t *testing.T) {
			h, store, delivery := pendingReview(t)
			putTaskRecord(store, "teams/alpha/shared/tasks/t1/meta.json", map[string]any{
				"task_id": "t1", "main_task_id": "main", "status": state,
				"assigned_to": "@worker:test", "submission_id": "submission-1",
			})
			queued, err := h.retryAfterNativeFailure(t.Context(), &delivery, "matrix:$review")
			if err != nil || queued || delivery.Replays != 0 {
				t.Fatalf("terminal work was replayed: %+v %v", delivery, err)
			}
		})
	}
	h, _, delivery := pendingReview(t)
	if _, err := h.retryAfterNativeFailure(t.Context(), &delivery, "matrix:$foreign"); err == nil {
		t.Fatal("foreign native attempt was accepted")
	}
}

func TestCoordinationSlowActiveTurnNeverRetriesWithoutCompletionCallback(t *testing.T) {
	h, _, delivery := pendingReview(t)
	for range 3 {
		h.advance(t.Context(), &delivery, func() error { return nil })
	}
	if delivery.Replays != 0 || delivery.NativeID != "matrix:$review" {
		t.Fatal("polling or elapsed time retried an active native turn")
	}
}

func TestCoordinationCompletionWithUnknownEffectEndsNativeAdmission(t *testing.T) {
	h, store := coordinationFixture(t)
	putTaskRecord(store, "teams/alpha/shared/tasks/main/meta.json", map[string]any{
		"task_id": "main", "task_kind": "main", "team_id": "alpha", "status": "in_progress", "room_id": "!task:test",
		"task_plan": map[string]any{"id": "plan"},
		"tasks":     []any{map[string]any{"task_id": "t1", "status": "completed"}},
	})
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	event, err := h.resolve(t.Context(), coordinationEvent{Kind: "main_task_ready", MainTaskID: "main"}, caller)
	if err != nil {
		t.Fatal(err)
	}
	start := service.WorkerStart{InstanceID: "instance", ProcessID: "process", Runtime: "openhuman"}
	matrixStore := service.WorkerMatrixStore{Storage: store}
	if _, _, err := matrixStore.Start(t.Context(), "lead-runtime", start, ""); err != nil {
		t.Fatal(err)
	}
	operationKey := "control/task-native/" + canonicalNativeHash([]string{"default", "worker", "lead-cr", "task", "alpha", "main"}) + ".json"
	putTaskRecord(store, operationKey, map[string]any{
		"id": "operation", "team": "alpha", "task_id": "main", "action": "complete", "state": "unknown",
	})
	delivery := coordinationDelivery{Event: event, Transport: "matrix", Status: "running",
		NativeID: "matrix:$ready", NativeStart: &start}
	h.advance(t.Context(), &delivery, func() error { return nil })
	if delivery.Status != "failed" || delivery.Replays != 0 || delivery.NativeID != "matrix:$ready" {
		t.Fatalf("an unresolved completion was left eligible for replay: %+v", delivery)
	}
	data, _ := json.Marshal(delivery)
	if err := store.PutObject(t.Context(), coordinationDone+event.ID+".json", data); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/phase", strings.NewReader(`{"action":"begin","native_event_id":"$ready","process_id":"process"}`))
	r.SetPathValue("id", event.ID)
	r.Header.Set("X-AgentTeams-Process-ID", "process")
	w := httptest.NewRecorder()
	h.NativePhase(w, withCaller(r, caller))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"active":false`) || !strings.Contains(w.Body.String(), `"failed":true`) {
		t.Fatalf("terminal native admission %d: %s", w.Code, w.Body.String())
	}
	row, err := h.read(t.Context(), "teams/alpha/shared/tasks/main/meta.json")
	if err != nil || row["status"] != "in_progress" {
		t.Fatalf("terminating the receipt changed the main task: %v %v", row, err)
	}
}

func TestCoordinationHandoffWaitsForAllDurablePlans(t *testing.T) {
	h, store := coordinationFixture(t)
	event, err := h.resolve(t.Context(), coordinationEvent{Kind: "handoff", Recipient: "@lead:test",
		OriginEventID: "source", SourceRoute: map[string]any{"target_session": "!source:test", "target_user": "@human:test"},
		Tasks: []mainTaskRequest{{TaskID: "main-a"}, {TaskID: "main-b"}}},
		&authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "manager"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"main-a", "main-b"} {
		putTaskRecord(store, "teams/alpha/shared/tasks/"+id+"/meta.json", map[string]any{
			"task_id": id, "task_kind": "main", "status": "planned",
		})
	}
	delivery := coordinationDelivery{Event: event, Transport: "matrix", Status: "running", NativeID: "matrix:$handoff"}
	h.advance(t.Context(), &delivery, func() error { return nil })
	if delivery.Status == "completed" {
		t.Fatal("Matrix delivery completed an unplanned handoff")
	}
	putTaskRecord(store, "teams/alpha/shared/tasks/main-a/meta.json", map[string]any{
		"task_id": "main-a", "task_kind": "main", "status": "in_progress", "task_plan": map[string]any{"id": "plan-a"},
	})
	ids, err := h.handoffPendingTaskIDs(t.Context(), event)
	if err != nil || len(ids) != 1 || ids[0] != "main-b" {
		t.Fatalf("remaining plans: %v %v", ids, err)
	}
	h.advance(t.Context(), &delivery, func() error { return nil })
	if delivery.Status == "completed" {
		t.Fatal("first durable plan completed a multi-task handoff")
	}
	putTaskRecord(store, "teams/alpha/shared/tasks/main-b/meta.json", map[string]any{
		"task_id": "main-b", "task_kind": "main", "status": "cancelled",
	})
	h.advance(t.Context(), &delivery, func() error { return nil })
	if delivery.Status != "completed" {
		t.Fatalf("settled handoff remains %s: %s", delivery.Status, delivery.Error)
	}
}

func TestRetryWakesNativeRecipientWithoutRepeatingPublicMessage(t *testing.T) {
	for _, runtime := range []string{"claudecode", "codex", "qwenpaw", "deepseek-harness", "hermes", "openhuman", "openclaw"} {
		e := coordinationEvent{Protocol: "task/v1", Kind: "main_task_ready", RecipientRuntime: runtime}
		d := coordinationDelivery{}
		if d.notificationEventType(e) != "m.room.message" {
			t.Fatalf("%s lost the initial public handoff", runtime)
		}
		d.Replays = 1
		internal := d.notificationEventType(e) == "org.agentteams.coordination"
		if internal != (runtime != "openclaw") {
			t.Fatalf("%s retry internal=%t", runtime, internal)
		}
	}
}

func pendingHandoff(t *testing.T) (*CoordinationHandler, *ossfake.Memory, coordinationDelivery) {
	t.Helper()
	h, store := coordinationFixture(t)
	event, err := h.resolve(t.Context(), coordinationEvent{Kind: "handoff", Recipient: "@lead:test",
		OriginEventID: "source", SourceRoute: map[string]any{"target_session": "!source:test", "target_user": "@human:test"},
		Tasks: []mainTaskRequest{{TaskID: "main"}}},
		&authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "default"})
	if err != nil {
		t.Fatal(err)
	}
	putTaskRecord(store, "teams/alpha/shared/tasks/main/meta.json", map[string]any{
		"task_id": "main", "task_kind": "main", "status": "planned",
	})
	return h, store, coordinationDelivery{Event: event, Transport: "matrix", Status: "running", NativeID: "matrix:$first", MatrixEventID: "$first", HandoffCheckAt: time.Now().Add(-time.Second)}
}

func TestLostHandoffRetriesThroughOutbox(t *testing.T) {
	h, store, d := pendingHandoff(t)
	key := coordinationPending + d.Event.ID + ".json"
	write := func() {
		data, _ := json.Marshal(d)
		if err := store.PutObject(t.Context(), key, data); err != nil {
			t.Fatal(err)
		}
	}
	step := func() coordinationDelivery {
		h.step(t.Context(), key)
		data, err := store.GetObject(t.Context(), key)
		var result coordinationDelivery
		if err != nil || json.Unmarshal(data, &result) != nil {
			t.Fatalf("missing receipt: %s %v", data, err)
		}
		return result
	}
	write()
	d = step()
	if d.Status != "queued" || d.NativeID != "" || d.Replays != 1 || len(d.PreviousNativeIDs) != 1 || d.PreviousNativeIDs[0] != "matrix:$first" {
		t.Fatalf("missed handoff remained %s, replays=%d, error=%s", d.Status, d.Replays, d.Error)
	}
	p := &TaskHandler{coordination: h}
	taskCreateSourceServer(t, p, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/send/org.agentteams.coordination/"+d.Event.ID+"-retry-1") {
			t.Errorf("expected an internal wake with a stable retry ID: %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"event_id": "$retry"})
	})
	d.NextAttempt = time.Time{}
	write()
	retry := step()
	if retry.NativeID != "matrix:$retry" || retry.Event.ID != d.Event.ID || retry.Event.Tasks[0].TaskID != "main" || !retry.HandoffCheckAt.After(time.Now()) {
		t.Fatalf("incorrect retry: %s %s %s", retry.NativeID, retry.Status, retry.Error)
	}
	// A late sync can deliver both events. Only the new one may start planning.
	matrixStore := service.WorkerMatrixStore{Storage: store}
	start := service.WorkerStart{InstanceID: "instance", ProcessID: "process", Runtime: "qwenpaw"}
	if _, _, err := matrixStore.Start(t.Context(), "lead-runtime", start, ""); err != nil {
		t.Fatal(err)
	}
	for _, native := range []string{"$first", "$retry"} {
		body, _ := json.Marshal(map[string]string{"action": "begin", "native_event_id": native, "process_id": start.ProcessID})
		r := httptest.NewRequest(http.MethodPost, "/phase", strings.NewReader(string(body)))
		r.SetPathValue("id", retry.Event.ID)
		r.Header.Set("X-AgentTeams-Process-ID", start.ProcessID)
		w := httptest.NewRecorder()
		h.NativePhase(w, withCaller(r, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}))
		var result struct {
			Active bool     `json:"active"`
			Tasks  []string `json:"pending_task_ids"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Active != (native == "$retry") ||
			(result.Active && (len(result.Tasks) != 1 || result.Tasks[0] != "main")) {
			t.Fatalf("begin %s: %d %s", native, w.Code, w.Body.String())
		}
	}
}

func TestLostHandoffRespectsReceiptAndRetryLimit(t *testing.T) {
	for _, scenario := range []string{"legacy", "recent", "started", "inbox", "context", "unreadable", "plan", "plan-during-retry", "exhausted"} {
		t.Run(scenario, func(t *testing.T) {
			h, store, d := pendingHandoff(t)
			want := "running"
			start := service.WorkerStart{InstanceID: "instance", ProcessID: "process", Runtime: "qwenpaw"}
			switch scenario {
			case "legacy":
				d.HandoffCheckAt = time.Time{}
			case "recent":
				d.HandoffCheckAt = time.Now().Add(time.Minute)
			case "started":
				s := service.WorkerMatrixStore{Storage: store}
				if _, _, err := s.Start(t.Context(), "lead-runtime", start, ""); err != nil {
					t.Fatal(err)
				}
				d.NativeStart = &start
			case "inbox", "context", "unreadable":
				key := "agents/lead-runtime/runtime/matrix/events/" + service.WorkerMatrixEventKey(d.Event.RoomID, d.MatrixEventID) + ".json"
				if scenario != "unreadable" {
					intent := "control"
					if scenario == "context" {
						intent = "context"
						want = "queued"
					}
					putTaskRecord(store, key, map[string]any{"schema_version": 1, "kind": "WorkerMatrixEvent", "member_prefix": "agents/lead-runtime", "room_id": d.Event.RoomID, "event_id": d.MatrixEventID, "intent": intent})
				} else {
					putTaskRecord(store, key, map[string]any{"invalid": true})
				}
			case "plan", "plan-during-retry":
				want = "completed"
				if scenario == "plan-during-retry" {
					d.NativeID, d.MatrixEventID, d.Status, d.Replays = "", "", "queued", 1
				}
				putTaskRecord(store, "teams/alpha/shared/tasks/main/meta.json", map[string]any{"task_id": "main", "task_plan": map[string]any{"id": "p"}})
			case "exhausted":
				d.Replays = maxMatrixExecutionRetries
				want = "failed"
			}
			native, replays := d.NativeID, d.Replays
			if scenario == "context" {
				native, replays = "", 1
			}
			h.advance(t.Context(), &d, func() error { return nil })
			if d.Status != want || d.NativeID != native || d.Replays != replays || (scenario == "legacy" && d.HandoffCheckAt.IsZero()) || (scenario == "unreadable" && d.Error == "") {
				t.Fatalf("status=%s native=%q replays=%d error=%q", d.Status, d.NativeID, d.Replays, d.Error)
			}
		})
	}
}

func TestLeaderCompletionRecoveryAfterFinalReply(t *testing.T) {
	h, store := coordinationFixture(t)
	ctx := t.Context()
	mainKey := "teams/alpha/shared/tasks/main/meta.json"
	main := map[string]any{
		"task_id": "main", "task_kind": "main", "team_id": "alpha", "status": "in_progress", "room_id": "!task:test",
		"task_plan": map[string]any{"id": "plan"},
		"tasks":     []any{map[string]any{"task_id": "t1", "status": "completed"}},
	}
	putTaskRecord(store, mainKey, main)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	event, err := h.resolve(ctx, coordinationEvent{Kind: "main_task_ready", MainTaskID: "main"}, caller)
	if err != nil {
		t.Fatal(err)
	}
	start := service.WorkerStart{InstanceID: "instance", ProcessID: "process", Runtime: "qwenpaw"}
	matrix := service.WorkerMatrixStore{Storage: store}
	if _, _, err := matrix.Start(ctx, "lead-runtime", start, ""); err != nil {
		t.Fatal(err)
	}
	original := coordinationDelivery{Event: event, Transport: "matrix", Status: "running", NativeID: "matrix:$ready", MatrixEventID: "$ready", NativeStart: &start}
	cp := &taskCheckpoint{SavedAt: time.Now().Add(-time.Hour).Format(time.RFC3339Nano), Result: &taskArtifact{Key: "result"}, Delivery: "delivered", ReplyEvent: "$reply"}
	run := taskExecution{State: "active", Generation: 1, InstanceID: start.InstanceID, ProcessID: start.ProcessID, Runtime: start.Runtime, Checkpoint: cp}
	write := func() {
		key := service.WorkerMatrixEventKey(event.RoomID, "$ready")
		putTaskRecord(store, "agents/lead-runtime/runtime/matrix/events/"+key+".json", map[string]any{
			"schema_version": 1, "kind": "WorkerMatrixEvent", "member_prefix": "agents/lead-runtime", "room_id": event.RoomID,
			"event_id": "$ready", "execution": run,
		})
	}
	check := func(d coordinationDelivery) coordinationDelivery {
		h.advance(ctx, &d, func() error { return nil })
		return d
	}
	wait := func() {
		t.Helper()
		write()
		if d := check(original); d.Replays != 0 || d.Status != "running" {
			t.Fatalf("premature recovery: %+v", d)
		}
	}
	cp.Delivery = "pending"
	wait()
	cp.Delivery = "delivered"
	cp.Operation = &taskOperation{State: "started"}
	wait()
	cp.Operation = nil
	run.ProcessID = "old"
	wait()
	run.ProcessID = start.ProcessID
	cp.SavedAt = time.Now().Format(time.RFC3339Nano)
	wait()
	cp.SavedAt = time.Now().Add(-2 * time.Minute).Format(time.RFC3339Nano)
	write()
	main["persist"] = map[string]any{"generation": "watch"}
	putTaskRecord(store, mainKey, main)
	if monitored := check(original); monitored.Status != "completed" || monitored.Replays != 0 {
		t.Fatal("delivered acceptance question must not be replayed alongside a persist watch")
	}
	savedCP := *cp
	cp.Delivery, cp.ReplyEvent = "pending", ""
	cp.Result = &taskArtifact{Key: "silent", Size: 8, SHA256: "b07800ad4773f8feebc6d0467596ecdf82f855d96b1b1a860e4f51462d288f89"}
	retry := func(expect bool) {
		t.Helper()
		write()
		attempt := original
		if queued, err := h.retryAfterNativeFailure(ctx, &attempt, attempt.NativeID); err != nil || queued != expect || (!expect && attempt.Status != "completed") {
			t.Fatalf("retry=%v delivery=%+v err=%v", queued, attempt, err)
		}
	}
	retry(false)
	cp.Operation = &taskOperation{State: "started"}
	retry(true)
	cp.Operation = nil
	cp.Result.SHA256 = "other"
	retry(true)
	*cp = savedCP
	write()
	delete(main, "persist")
	putTaskRecord(store, mainKey, main)
	d := check(original)
	if d.Status != "queued" || d.Replays != 1 || d.NativeID != "" || d.notificationEventType(event) != "org.agentteams.coordination" {
		t.Fatalf("missing internal recovery: %+v", d)
	}
	delayed := original
	delayed.CompletionCheckAt = time.Now().Add(time.Minute)
	if check(delayed).Replays != 0 {
		t.Fatal("inspected a reply before the next check")
	}
	main["task_cancellation"] = map[string]any{"id": "cancel"}
	putTaskRecord(store, mainKey, main)
	if check(d).Status != "ignored" {
		t.Fatal("cancellation must preempt a queued wake")
	}
	delete(main, "task_cancellation")
	putTaskRecord(store, mainKey, main)
	d.Status, d.NativeID, d.NativeStart = "running", "matrix:$ready", &start
	if check(d).Replays != 1 {
		t.Fatal("repeat wake for the same acceptance")
	}
	// A new attempt can itself finish without closing the same task.
	d.NativeID, d.MatrixEventID = "matrix:$second", "$second"
	putTaskRecord(store, "agents/lead-runtime/runtime/matrix/events/"+service.WorkerMatrixEventKey(event.RoomID, "$second")+".json", map[string]any{
		"schema_version": 1, "kind": "WorkerMatrixEvent", "member_prefix": "agents/lead-runtime", "room_id": event.RoomID,
		"event_id": "$second", "execution": run,
	})
	if got := check(d); got.Replays != 2 || got.Status != "queued" {
		t.Fatalf("new attempt was not recovered: %+v", got)
	}
	operationKey := canonicalNativeLedgerKey([]string{"default", "worker", "lead-cr", "task", "alpha", "main"})
	putTaskRecord(store, operationKey, map[string]any{"team": "alpha", "task_id": "main", "action": "complete", "state": "started"})
	wait()
	main["status"] = "completed"
	putTaskRecord(store, mainKey, main)
	if check(original).Status != "completed" {
		t.Fatal("closure receipt must win")
	}
}

func TestLeaderRecoveryAfterStartedPhase(t *testing.T) {
	for _, fixture := range []func(*testing.T) (*CoordinationHandler, *ossfake.Memory, coordinationDelivery){pendingHandoff, pendingReview} {
		h, store, d := fixture(t)
		t.Run(d.Event.Kind, func(t *testing.T) {
			start := service.WorkerStart{InstanceID: "instance", ProcessID: "process", Runtime: "qwenpaw"}
			matrix := service.WorkerMatrixStore{Storage: store}
			if _, _, err := matrix.Start(t.Context(), "lead-runtime", start, ""); err != nil {
				t.Fatal(err)
			}
			d.NativeStart = &start
			cp := &taskCheckpoint{SavedAt: time.Now().Add(-2 * time.Minute).Format(time.RFC3339Nano), Result: &taskArtifact{Key: "result"}, Delivery: "delivered", ReplyEvent: "$reply"}
			run := taskExecution{State: "active", Generation: 1, InstanceID: start.InstanceID, ProcessID: start.ProcessID, Runtime: start.Runtime, Checkpoint: cp}
			check := func(before coordinationDelivery) coordinationDelivery {
				key := service.WorkerMatrixEventKey(before.Event.RoomID, before.MatrixEventID)
				putTaskRecord(store, "agents/lead-runtime/runtime/matrix/events/"+key+".json", map[string]any{"schema_version": 1, "kind": "WorkerMatrixEvent", "member_prefix": "agents/lead-runtime", "room_id": before.Event.RoomID, "event_id": before.MatrixEventID, "execution": run})
				h.advance(t.Context(), &before, func() error { return nil })
				return before
			}
			run.State = "needs_verification"
			if check(d).Replays != 0 {
				t.Fatal("retried before verification")
			}
			run.State = "active"
			cp.Operation = &taskOperation{State: "started"}
			if check(d).Replays != 0 {
				t.Fatal("retried an unresolved operation")
			}
			cp.Operation = nil
			if got := check(d); got.Status != "queued" || got.Replays != 1 {
				t.Fatalf("ended phase not retried: %s %d", got.Status, got.Replays)
			}
			d.Replays = maxMatrixExecutionRetries
			if check(d).Status != "failed" {
				t.Fatal("exhausted phase left running")
			}
			if d.Event.Kind == "task_submitted" {
				child, err := h.read(t.Context(), "teams/alpha/shared/tasks/t1/meta.json")
				if err != nil {
					t.Fatal(err)
				}
				child["decision_class"], child["result_status"] = "r1", "SUCCESS"
				putTaskRecord(store, "teams/alpha/shared/tasks/t1/meta.json", child)
				if pending, err := h.coordinationPhasePending(t.Context(), d.Event); err != nil || !pending {
					t.Fatal("first approval prompt must be admitted", err)
				}
				retry := d
				if queued, err := h.retryAfterNativeFailure(t.Context(), &retry, d.NativeID); err != nil || queued || retry.Status != "completed" || retry.Replays != d.Replays {
					t.Fatal("approval wait must settle the notice for card delivery", err)
				}
				if got := check(d); got.Status != "completed" || got.Replays != d.Replays {
					t.Fatalf("replayed pending human approval: %s", got.Status)
				}
			}
		})
	}
}

func TestLeaderPhaseReceiptGaps(t *testing.T) {
	for _, kind := range []string{"task_submitted", "main_task_ready"} {
		t.Run(kind, func(t *testing.T) {
			h, store, d := pendingReview(t)
			if kind == "main_task_ready" {
				putTaskRecord(store, "teams/alpha/shared/tasks/main/meta.json", map[string]any{
					"task_id": "main", "task_kind": "main", "team_id": "alpha", "status": "in_progress", "room_id": "!task:test",
					"task_plan": map[string]any{"id": "plan"}, "tasks": []any{map[string]any{"task_id": "t1", "status": "completed"}},
				})
				e, err := h.resolve(t.Context(), coordinationEvent{Kind: kind, MainTaskID: "main"}, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
				if err != nil {
					t.Fatal(err)
				}
				d.Event = e
			}
			check := func(d coordinationDelivery) coordinationDelivery {
				h.advance(t.Context(), &d, func() error { return nil })
				return d
			}
			if got := check(d); got.Status != "running" || got.Replays != 0 {
				t.Fatal("retried before receipt deadline")
			}
			d.HandoffCheckAt = time.Now().Add(-time.Minute)
			if got := check(d); got.Status != "queued" || got.Replays != 1 || got.notificationEventType(d.Event) != "org.agentteams.coordination" {
				t.Errorf("lost wake not recovered internally: %s %d", got.Status, got.Replays)
			}
			key := "agents/lead-runtime/runtime/matrix/events/" + service.WorkerMatrixEventKey(d.Event.RoomID, d.MatrixEventID) + ".json"
			entry := map[string]any{"schema_version": 1, "kind": "WorkerMatrixEvent", "member_prefix": "agents/lead-runtime", "room_id": d.Event.RoomID, "event_id": d.MatrixEventID, "intent": "control"}
			putTaskRecord(store, key, entry)
			if got := check(d); got.Status != "running" || got.Replays != 0 {
				t.Fatal("replayed queued work")
			}
			start := service.WorkerStart{InstanceID: "instance", ProcessID: "process", Runtime: "qwenpaw"}
			matrix := service.WorkerMatrixStore{Storage: store}
			if _, _, err := matrix.Start(t.Context(), "lead-runtime", start, ""); err != nil {
				t.Fatal(err)
			}
			run := taskExecution{Generation: 1, State: "failed", RecoveryFailures: maxMatrixExecutionRetries + 1, InstanceID: start.InstanceID, ProcessID: start.ProcessID, Runtime: start.Runtime}
			entry["execution"] = run
			putTaskRecord(store, key, entry)
			if got := check(d); got.Status != "failed" || got.Error == "" {
				t.Errorf("exhausted inbox before begin: %s", got.Status)
			}
			d.NativeStart = &start
			if got := check(d); got.Status != "failed" || got.Error == "" || got.HandoffRetryable {
				t.Errorf("exhausted phase after begin: %s", got.Status)
			}
			run.State = "active"
			entry["execution"] = run
			putTaskRecord(store, key, entry)
			if got := check(d); got.Status != "running" || got.Replays != 0 {
				t.Fatal("replayed active turn")
			}
		})
	}
}

func TestMissingReviewReceiptWaitsForDecisionWithoutAnotherTurn(t *testing.T) {
	h, store, d := pendingReview(t)
	key := "teams/alpha/shared/tasks/t1/meta.json"
	child, err := h.read(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	child["decision_class"], child["result_status"] = "r1", "SUCCESS"
	putTaskRecord(store, key, child)
	d.HandoffCheckAt = time.Now().Add(-time.Minute)
	h.advance(t.Context(), &d, func() error { return nil })
	if d.Status != "completed" || d.Replays != 0 {
		t.Fatalf("missing receipt replayed pending approval: %s %d", d.Status, d.Replays)
	}
	child, err = h.read(t.Context(), key)
	if err != nil || humanReviewState(child) != "pending" {
		t.Fatalf("settling notification must preserve the approval: %v", err)
	}
}

func TestSelfAssignmentIsInternalWithReceiptAndNoMention(t *testing.T) {
	e := coordinationEvent{ID: "receipt", Protocol: "task/v1", Kind: "task_assigned", Actor: "@worker:test", Recipient: "@worker:test", TaskID: "deploy", Handoff: "verify the updated commit"}
	plan := map[string]any{"tasks": []any{map[string]any{"task_id": "deploy", "title": "更新草稿"}}}
	for _, rt := range []string{"codex", "qwenpaw", "hermes", "claudecode", "antigravity", "deepseek-harness", "openhuman", "qoder-subscription", "legacy"} {
		e.RecipientRuntime = rt
		for _, replay := range []int{0, 1} {
			d := coordinationDelivery{Replays: replay}
			if (d.notificationEventType(e) == "org.agentteams.coordination") != (rt != "legacy") {
				t.Fatal(rt, replay)
			}
		}
	}
	for _, c := range []map[string]any{coordinationMatrixNotification(e, plan), compactMatrixNotification(e)} {
		if c["msgtype"] != "m.notice" || c["formatted_body"] != nil || len(coordinationMap(c, "m.mentions")["user_ids"].([]string)) != 0 || coordinationMap(c, "org.agentteams.coordination") == nil {
			t.Fatal(c)
		}
	}
	if coordinationMatrixNotification(e, plan)["body"] != "接下来我会处理「更新草稿」。" {
		t.Fatal("wrong fallback")
	}
	e.Actor = "@other:test"
	e.RecipientRuntime = "codex"
	if (coordinationDelivery{}).notificationEventType(e) != "m.room.message" || coordinationMap(coordinationMatrixNotification(e, plan), "m.mentions")["user_ids"].([]string)[0] != e.Recipient {
		t.Fatal("lost real handoff")
	}
}

func TestReadyInstructionsPreserveOngoingGoal(t *testing.T) {
	for _, delivery := range []string{"", "rework"} {
		data, err := json.Marshal(coordinationPayload(coordinationEvent{Kind: "main_task_ready", MainTaskID: "main", DeliveryID: delivery}))
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		if !strings.Contains(text, "keep monitoring enabled, return NO_REPLY") || !strings.Contains(text, "action complete") || strings.Contains(text, "get on the main task now") {
			t.Fatalf("conflicting readiness instructions for delivery %q", delivery)
		}
	}
}
