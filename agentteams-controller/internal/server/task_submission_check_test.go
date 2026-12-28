package server

import (
	"context"
	"encoding/json"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRecoveryChecksDeliveredUnsubmittedNodeOnce(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if r := callPlan(h, leader, planRequest()); r.Code != 200 {
		t.Fatal(r.Body.String())
	}
	mainKey := "teams/alpha/shared/tasks/main/meta.json"
	raw, _ := store.GetObject(t.Context(), mainKey)
	var main map[string]any
	if err := json.Unmarshal(raw, &main); err != nil {
		t.Fatal(err)
	}
	main["status"] = "in_progress"
	putTask(store, mainKey, main)
	id := taskPlanExecutionID("alpha", "main", "A")
	key := "teams/alpha/shared/tasks/" + id + "/meta.json"
	data, _ := store.GetObject(t.Context(), key)
	var node map[string]any
	if err := json.Unmarshal(data, &node); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var content map[string]any
		_ = json.NewDecoder(r.Body).Decode(&content)
		mentions, _ := coordinationMap(content, "m.mentions")["user_ids"].([]any)
		if r.Header.Get("Authorization") != "Bearer worker-token" || len(mentions) != 1 || mentions[0] != "@lead:test" || content["org.agentteams.progress_only"] != false || !strings.Contains(coordinationString(content, "body"), id) {
			t.Errorf("invalid review: %+v", content)
		}
		_, _ = w.Write([]byte(`{"event_id":"$check"}`))
	}))
	defer server.Close()
	h.coordination.deps.MatrixConfig.ServerURL = server.URL
	node["status"] = "in_progress"
	cp := &taskCheckpoint{SavedAt: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), Operation: &taskOperation{State: "started"}}
	run := &taskExecution{State: "active", Generation: 1, ReplyGeneration: 1, Checkpoint: cp}
	node["execution"] = run
	scan := func() {
		putTask(store, key, node)
		h.recoverTaskNotifications(t.Context())
	}
	scan()
	cp.Result = &taskArtifact{Key: "result"}
	cp.Delivery = "delivered"
	cp.ReplyEvent = "$reply"
	scan()
	cp.Operation = nil
	run.ReplyGeneration = 0
	scan()
	run.ReplyGeneration = 1
	node["submission_id"] = "receipt"
	scan()
	delete(node, "submission_id")
	node["task_cancellation"] = map[string]any{"id": "cancel"}
	scan()
	delete(node, "task_cancellation")
	cp.Delivery = "pending"
	scan()
	cp.Delivery = "delivered"
	cp.RemainingSteps = []string{"await result"}
	scan()
	cp.RemainingSteps = nil
	node["assigned_to"] = "second-cr"
	scan()
	node["assigned_to"] = "worker-cr"
	cp.SavedAt = time.Now().UTC().Format(time.RFC3339)
	scan()
	if n := calls.Load(); n != 0 {
		t.Fatalf("premature checks: %d", n)
	}
	cp.SavedAt = time.Now().Add(-45 * time.Second).UTC().Format(time.RFC3339)
	scan()
	var snapshot map[string]json.RawMessage
	raw, _ = store.GetObject(t.Context(), key)
	_ = json.Unmarshal(raw, &snapshot)
	recovery := NewTaskRecoveryHandler(h, ServerDeps{})
	if recovery.leaderCheck(t.Context(), key, snapshot, []string{"@lead:test"}) == nil || recovery.leaderCheck(t.Context(), key, snapshot, []string{"stranger"}) != nil || calls.Load() != 0 {
		t.Fatal("Leader discovery failed or sent a room message")
	}
	recovery.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return "instance", "runtime", nil
	}
	leader.MatrixUserID = "@lead:test"
	expected := *recovery.leaderCheck(t.Context(), key, snapshot, []string{leader.MatrixUserID})
	post := func(caller authpkg.CallerIdentity, check leaderTaskCheck, want int) {
		b, _ := json.Marshal(check)
		r := withCaller(httptest.NewRequest("POST", "/api/v1/tasks/submission-check", strings.NewReader(string(b))), &caller)
		w := httptest.NewRecorder()
		recovery.RequestSubmissionCheck(w, r)
		if w.Code != want {
			t.Fatalf("check: %d %s", w.Code, w.Body)
		}
	}
	worker := *leader
	worker.Role = authpkg.RoleWorker
	post(worker, expected, 403)
	stale := expected
	stale.Generation++
	post(*leader, stale, 200)
	if calls.Load() != 0 {
		t.Fatal("stale check")
	}
	post(*leader, expected, 200)
	post(*leader, expected, 200)
	h.recoverTaskNotifications(t.Context())
	if calls.Load() != 1 {
		t.Fatal("duplicate or missing early notification", calls.Load())
	}
	calls.Store(0)
	node["leader_checked_reply"] = cp.ReplyEvent
	cp.SavedAt = time.Now().Add(-3 * time.Minute).UTC().Format(time.RFC3339)
	scan()
	if calls.Load() != 0 {
		t.Fatal("Leader action ignored")
	}
	delete(node, "leader_checked_reply")
	cp.SavedAt = time.Now().Add(-3 * time.Minute).UTC().Format(time.RFC3339)
	scan()
	h.recoverTaskNotifications(t.Context())
	h.settledTaskVersions = nil // Restart with only the persisted receipt.
	h.recoverTaskNotifications(t.Context())
	if n := calls.Load(); n != 1 {
		t.Fatalf("got %d checks, want 1", n)
	}
	data, _ = store.GetObject(t.Context(), key)
	var final map[string]any
	_ = json.Unmarshal(data, &final)
	if final["status"] != "in_progress" || final["submission_id"] != nil || !strings.Contains(string(data), "$check") {
		t.Fatal("expected only a review receipt")
	}

	node["task_notifications"] = final["task_notifications"]
	run.Generation, run.ReplyGeneration = 2, 2
	scan() // same reply redelivered
	if calls.Load() != 1 {
		t.Fatal("duplicate reply triggered reminder")
	}
	cp.ReplyEvent = "$second"
	scan()
	h.settledTaskVersions = nil
	h.recoverTaskNotifications(t.Context())
	if calls.Load() != 2 {
		t.Fatal("new generation did not receive exactly one check")
	}
	prior := coordinationMap(coordinationMap(node, "task_notifications"), "submission-check")
	delete(prior, "checked_generation")
	delete(prior, "checked_reply")
	run.Generation, run.ReplyGeneration = 3, 3
	cp.ReplyEvent = "$third"
	scan()
	if calls.Load() != 3 {
		t.Fatal("legacy receipt blocked recovery")
	}
}

func TestAmendmentAfterCheckedDelivery(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if r := callPlan(h, leader, planRequest()); r.Code != 200 {
		t.Fatal(r.Body.String())
	}
	root := "teams/alpha/shared/tasks/"
	key := root + taskPlanExecutionID("alpha", "main", "A") + "/meta.json"
	load := func(k string) map[string]any {
		b, _ := store.GetObject(t.Context(), k)
		var v map[string]any
		_ = json.Unmarshal(b, &v)
		return v
	}
	main := load(root + "main/meta.json")
	main["status"] = "in_progress"
	putTask(store, root+"main/meta.json", main)
	n := load(key)
	n["status"] = "in_progress"
	n["execution"] = &taskExecution{State: "active", Generation: 1, ReplyGeneration: 1, Checkpoint: &taskCheckpoint{ReplyEvent: "$old", Delivery: "delivered", Result: &taskArtifact{Key: "done"}, SavedAt: time.Now().Add(-time.Hour).Format(time.RFC3339)}}
	n["leader_checked_reply"] = "$old"
	n["amend_notification"] = "amended-new"
	intents := coordinationMap(n, "task_notifications")
	event := coordinationMap(coordinationMap(intents, "assigned"), "event")
	intents["submission-check"] = map[string]any{"event": event, "checked_reply": "$old", "checked_generation": 1, "status": "queued"}
	intents["amended-new"] = map[string]any{"event": event, "event_id": "$wake", "actor_name": "lead-cr", "actor_role": "team-leader", "status": "queued", "recipient": "@worker:test"}
	room := coordinationString(n, "room_id")
	run := "runtime:message:" + room + ":$wake"
	var state atomic.Value
	state.Store("running")
	var sent atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			if r.Header.Get("Authorization") != "Bearer leader-token" {
				t.Error("wrong reader")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"chunk": []any{
				map[string]any{"sender": "@worker:test", "type": "m.room.message", "event_id": "$fresh", "origin_server_ts": time.Now().Add(-3 * time.Minute).UnixMilli(), "content": map[string]any{"msgtype": "m.text", "org.agentteams.run_id": run, "m.relates_to": map[string]any{"m.in_reply_to": map[string]string{"event_id": "$wake"}}}},
				map[string]any{"sender": "@worker:test", "type": "m.room.message", "content": map[string]any{"msgtype": "m.notice", "org.agentteams.progress_only": true}},
				map[string]any{"sender": "@worker:test", "type": "m.room.message", "content": map[string]any{"com.agentteams.execution": map[string]any{"status": state.Load(), "message_run_id": run}}},
			}})
			return
		}
		sent.Add(1)
		_, _ = w.Write([]byte(`{"event_id":"$sent"}`))
	}))
	defer server.Close()
	h.coordination.deps.MatrixConfig.ServerURL = server.URL
	check := func() *leaderTaskCheck {
		putTask(store, key, n)
		raw, _ := store.GetObject(t.Context(), key)
		var snap map[string]json.RawMessage
		_ = json.Unmarshal(raw, &snap)
		return h.recovery.leaderCheck(t.Context(), key, snap, []string{"@lead:test"})
	}
	if check() != nil {
		t.Fatal("running")
	}
	state.Store("completed")
	for _, s := range []string{"waiting_user", "waiting_approval", "paused"} {
		n["session_state"] = s
		if check() != nil {
			t.Fatal(s)
		}
	}
	delete(n, "session_state")
	if c := check(); c == nil || c.Reply != "$fresh" || c.Amendment != "amended-new" {
		t.Fatalf("missed amended turn %+v room=%q", c, room)
	}
	h.recoverTaskNotifications(t.Context())
	h.recoverTaskNotifications(t.Context())
	if sent.Load() != 1 {
		t.Fatalf("sent %d", sent.Load())
	}
	n = load(key)
	if check() != nil {
		t.Fatal("duplicate")
	}
}

func TestAmendmentReceiptBindsOpaqueRunAndSource(t *testing.T) {
	reply := roomTurnEvent{ID: "$result", Sender: "@worker:test", Type: "m.room.message", TS: 1234}
	reply.Content.Msg = "m.text"
	reply.Content.Run = "opaque-123"
	reply.Content.Relation.Reply.ID = "$wake"
	done := roomTurnEvent{Sender: reply.Sender, Type: reply.Type}
	done.Content.Execution.Status = "completed"
	done.Content.Execution.Run = reply.Content.Run
	for _, pair := range [][]roomTurnEvent{{reply, done}, {done, reply}} {
		if id, stamp := amendmentReply(pair, reply.Sender, "$wake"); id != reply.ID || stamp.UnixMilli() != reply.TS {
			t.Fatal("missed completion")
		}
	}
	for _, tc := range []string{"sender", "source", "run", "empty", "busy", "duplicate", "progress"} {
		r, d := reply, done
		switch tc {
		case "sender":
			d.Sender = "@another:test"
		case "source":
			r.Content.Relation.Reply.ID = "$previous"
		case "run":
			d.Content.Execution.Run = "other"
		case "empty":
			r.Content.Run = ""
			d.Content.Execution.Run = ""
		case "busy":
			d.Content.Execution.Status = "running"
		case "duplicate":
			d = r
		case "progress":
			r.Content.Progress = true
		}
		if id, _ := amendmentReply([]roomTurnEvent{r, d}, reply.Sender, "$wake"); id != "" {
			t.Error(tc)
		}
	}
}

func TestStalledExecutionNotifiesOwningLeaderOnce(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if r := callPlan(h, leader, planRequest()); r.Code != 200 {
		t.Fatal(r.Body.String())
	}
	root := "teams/alpha/shared/tasks/"
	key := root + taskPlanExecutionID("alpha", "main", "A") + "/meta.json"
	load := func(k string) map[string]any {
		b, _ := store.GetObject(t.Context(), k)
		var v map[string]any
		_ = json.Unmarshal(b, &v)
		return v
	}
	main := load(root + "main/meta.json")
	main["status"] = "in_progress"
	putTask(store, root+"main/meta.json", main)
	n := load(key)
	n["status"] = "in_progress"
	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	fresh := time.Now().UTC().Format(time.RFC3339)
	run := &taskExecution{State: "active", Generation: 7}
	n["execution"] = run
	n["history"] = []any{map[string]any{"action": "amend: bounded tests", "ts": old}, map[string]any{"action": "amend: check again", "ts": fresh}}
	n["amend_notification"] = "amended-new"
	intents := coordinationMap(n, "task_notifications")
	event := coordinationMap(coordinationMap(intents, "assigned"), "event")
	intents["amended-new"] = map[string]any{"event": event, "event_id": "$wake", "actor_name": "lead-cr", "actor_role": "team-leader", "status": "queued", "recipient": "@worker:test"}
	worker, err := h.coordination.worker(t.Context(), "worker-cr")
	if err != nil {
		t.Fatal(err)
	}
	count := 1
	worker.Status.AgentStatus = "running"
	worker.Status.RunningTaskCount = &count
	setActive := func(ts string) {
		worker.Status.LastActiveAt = ts
		if err := h.coordination.deps.Client.Update(t.Context(), worker); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int32
	var page atomic.Value
	page.Store([]byte(`{"chunk":[]}`))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			if r.Header.Get("Authorization") != "Bearer leader-token" {
				t.Error("wrong evidence reader")
			}
			_, _ = w.Write(page.Load().([]byte))
			return
		}
		calls.Add(1)
		var content map[string]any
		_ = json.NewDecoder(r.Body).Decode(&content)
		mentions, _ := coordinationMap(content, "m.mentions")["user_ids"].([]any)
		text := coordinationString(content, "body")
		valid := strings.Contains(text, "第 11 代至少 10 分钟") || strings.Contains(text, "第 12 代执行中断") && !strings.Contains(text, "private") || strings.Contains(text, "尚未认领") && !strings.Contains(text, "retry-execution") ||
			strings.Contains(text, "第 7 代") && strings.Contains(text, "retry-execution") ||
			strings.Contains(text, "第 8 代") && strings.Contains(text, "尚未完成准备") ||
			(strings.Contains(text, "第 9 代") || strings.Contains(text, "第 10 代")) && strings.Contains(text, "禁止重复执行") && !strings.Contains(text, "retry-execution")
		if len(mentions) != 1 || mentions[0] != "@lead:test" || !valid {
			t.Errorf("wrong escalation %+v", content)
		}
		_, _ = w.Write([]byte(`{"event_id":"$stall"}`))
	}))
	defer server.Close()
	h.coordination.deps.MatrixConfig.ServerURL = server.URL
	scan := func() {
		putTask(store, key, n)
		h.recoverTaskNotifications(t.Context())
	}
	setActive(fresh)
	scan()
	setActive(old)
	for k, v := range map[string]any{"session_state": "waiting_approval", "decision_status": "pending", "submission_id": "done", "task_cancellation": map[string]any{"id": "stop"}} {
		n[k] = v
		scan()
		delete(n, k)
	}
	run.Checkpoint = &taskCheckpoint{SavedAt: fresh}
	scan()
	run.Checkpoint = &taskCheckpoint{SavedAt: old, Operation: &taskOperation{State: "started"}}
	scan()
	if calls.Load() != 0 {
		t.Fatal("unsafe escalation")
	}
	run.Checkpoint = nil
	run.ClaimedAt = fresh
	scan()
	if calls.Load() != 0 {
		t.Fatal("new generation inherited the prior timeout")
	}
	run.ClaimedAt = old
	setActive(fresh) // another execution on the same Worker is making progress
	delete(n, "amend_notification")
	delete(intents, "amended-new")
	n["history"] = []any{map[string]any{"action": "ack_task", "ts": old}}
	scan()
	h.recoverTaskNotifications(t.Context())
	after := load(key)
	if calls.Load() != 1 || after["status"] != "in_progress" || coordinationMap(after, "execution")["generation"] != float64(7) || coordinationMap(coordinationMap(after, "task_notifications"), stallCheckKind)["checked_generation"] != float64(7) {
		t.Fatalf("calls=%d intents=%v", calls.Load(), after["task_notifications"])
	}
	for _, generation := range []uint64{8, 9, 10} {
		run.Generation = generation
		switch generation {
		case 8:
			n["status"] = "assigned"
		case 9:
			n["status"] = "in_progress"
			run.State = "needs_verification"
			run.Checkpoint = &taskCheckpoint{SavedAt: old, Operation: &taskOperation{ID: "tools:pending", State: "started"}}
		case 10:
			run.State = "active"
			run.Interrupted = run.Checkpoint.Operation
			run.Checkpoint.Operation = nil
		}
		scan()
		h.recoverTaskNotifications(t.Context())
		if calls.Load() != int32(generation-6) {
			t.Fatalf("generation %d: got %d checks", generation, calls.Load())
		}
	}
	delete(n, "execution")
	n["status"] = "assigned"
	coordinationMap(intents, "assigned")["updated_at"] = old
	scan()
	h.recoverTaskNotifications(t.Context())
	if calls.Load() != 5 || stalledIssue(load(key), taskExecution{}) == nil {
		t.Fatal("unclaimed assignment was not flagged exactly once")
	}

	// Missing optional heartbeat fields must not hide an old task with no checkpoint.
	worker.Status.RunningTaskCount = nil
	setActive("")
	n["status"] = "in_progress"
	n["execution"] = &taskExecution{State: "active", Generation: 11}
	scan()
	h.recoverTaskNotifications(t.Context())
	if calls.Load() != 6 {
		t.Fatal("missing heartbeat prevented fallback", calls.Load())
	}

	// An authenticated failure push only triggers review after the latest
	// room event agrees with the task, worker and generation.
	n["execution"] = &taskExecution{State: "active", Generation: 12, ClaimedAt: fresh}
	n["history"] = []any{map[string]any{"ts": fresh, "action": "ack_task"}}
	e := map[string]any{"event_id": "$failed", "sender": "@worker:test", "type": "m.room.message", "room_id": n["room_id"], "origin_server_ts": time.Now().UnixMilli(),
		"content": map[string]any{"org.agentteams.progress_only": true, "msgtype": "m.notice", "org.agentteams.run": map[string]any{
			"version": "1", "run_id": "task:alpha:" + n["task_id"].(string) + ":12", "blocks": []any{map[string]any{"type": "error", "message": "private", "payload": map[string]any{"kind": "failed"}}}}}}
	chunk, _ := json.Marshal([]any{e})
	page.Store([]byte(`{"chunk":` + string(chunk) + `}`))
	app := NewAppserviceHandler("hs", nil)
	app.onRunFailure = h.observeRunFailure
	push := func(raw string) {
		req := httptest.NewRequest("PUT", "/_matrix/app/v1/transactions/1", strings.NewReader(`{"events":`+raw+`}`))
		req.Header.Set("Authorization", "Bearer hs")
		rec := httptest.NewRecorder()
		app.HandleTransactions(rec, req)
		if rec.Code != 200 {
			t.Fatal(rec.Code)
		}
		scan()
	}
	push(strings.ReplaceAll(string(chunk), `"kind":"failed"`, `"kind":"quiet"`))
	push(strings.ReplaceAll(string(chunk), `:12"`, `:11"`))
	push(strings.ReplaceAll(string(chunk), "$failed", "$old"))
	if calls.Load() != 6 {
		t.Fatal("unconfirmed signal caused alert")
	}
	push(string(chunk))
	h.recoverTaskNotifications(t.Context())
	if calls.Load() != 7 || load(key)["status"] != "in_progress" {
		t.Fatalf("got %d, expected a single interruption alert", calls.Load())
	}

}

func TestExecutionEvidenceScopeAndRedaction(t *testing.T) {
	const worker = "@worker:test"
	const run = "task:alpha:exec-1:7"
	cutoff := time.UnixMilli(10000)
	for _, tc := range []struct{ status, result, want string }{
		{"running", `null`, "未见结束"},
		{"failed", `{"exit_code":127,"output":"private"}`, "PATH"},
		{"failed", `{"exit_code":126}`, "执行权限"},
		{"failed", `{"code":"ECONNREFUSED"}`, "连接被拒绝"},
		{"failed", `{"code":"ETIMEDOUT"}`, "超时"},
		{"failed", `{"code":"EACCES"}`, "权限不足"},
		{"failed", `{"error":"private"}`, "具体原因"},
		{"succeeded", `{}`, "已成功"},
	} {
		var e roomTurnEvent
		raw := `{"type":"m.room.message","sender":"@worker:test","origin_server_ts":5000,"content":{"org.agentteams.run":{"run_id":"task:alpha:exec-1:7","blocks":[{"type":"tool_call","tool_name":"execute_command","arguments":{"command":"private"},"status":"` + tc.status + `","result":` + tc.result + `} ]}}}`
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			t.Fatal(err)
		}
		events := []roomTurnEvent{e}
		if got, active := executionEvidence(events, worker, run, cutoff); active || !strings.Contains(got, tc.want) || strings.Contains(got, "private") {
			t.Fatal(got)
		}
		if got, _ := executionEvidence(events, worker, "task:alpha:exec-1:8", cutoff); !strings.Contains(got, "未确认") {
			t.Fatal(got)
		}
		if got, _ := executionEvidence(events, "@other:test", run, cutoff); !strings.Contains(got, "未确认") {
			t.Fatal(got)
		}
		if _, active := executionEvidence(events, worker, run, time.UnixMilli(1000)); !active {
			t.Fatal("recent tool ignored")
		}
	}
}

func TestExecutionRecoveryContextIsScoped(t *testing.T) {
	record := map[string]any{"task_notifications": map[string]any{stallCheckKind: map[string]any{"checked_generation": 7, "progress_evidence": "reported timeout"}}}
	run := taskExecution{Generation: 7, ProcessID: "secret-process", State: "active", Checkpoint: &taskCheckpoint{Operation: &taskOperation{ID: "secret-op", State: "unknown"}, Result: &taskArtifact{Key: "secret-key"}}}
	view := executionRecoveryContext(record, run)
	raw, _ := json.Marshal(view)
	if !view.OperationPending || !view.ResultSaved || view.ObservedProgress != "reported timeout" || strings.Contains(string(raw), "secret") {
		t.Fatalf("bad recovery view %s", raw)
	}
	run.Generation++
	if executionRecoveryContext(record, run).ObservedProgress != "" {
		t.Fatal("inherited obsolete progress")
	}
}

func TestConfirmedFailureRequiresLatestMatchingWorkerRun(t *testing.T) {
	var event roomTurnEvent
	if err := json.Unmarshal([]byte(`{"event_id":"$end","sender":"@dev:test","type":"m.room.message","origin_server_ts":1000,"content":{"org.agentteams.progress_only":true,"org.agentteams.run":{"version":"1","run_id":"task:t:x:1","blocks":[{"type":"error","payload":{"kind":"failed"}}]}}}`), &event); err != nil {
		t.Fatal(err)
	}
	match := func(events ...roomTurnEvent) time.Time {
		return confirmedFailure(events, "@dev:test", "task:t:x:1", "$end")
	}
	other := event
	other.Sender = "@other:test"
	newer := event
	newer.ID = "$resume"
	if !match(other).IsZero() || !match(newer, event).IsZero() || match(other, event).UnixMilli() != 1000 || failureAfter(match(event), "1970-01-01T00:00:02Z") {
		t.Fatal("incorrect interruption attribution")
	}
}
