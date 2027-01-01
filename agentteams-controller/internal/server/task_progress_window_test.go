package server

import (
	"encoding/json"
	"fmt"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestProgressWindowPersistentJoinFailure(t *testing.T) {
	h, s, c, m := taskPlanFixture(t)
	m.joinBlocked = "worker-token"
	p := planRequest()
	p.Nodes = p.Nodes[:1]
	if r := callPlan(h, c, p); r.Code != 200 {
		t.Fatal(r.Code)
	}
	for i := 0; i < 5; i++ {
		h.recoverTaskNotifications(t.Context())
	}
	k := "teams/alpha/shared/tasks/"
	x, _ := h.coordination.read(t.Context(), k+taskPlanExecutionID("alpha", "main", "A")+"/meta.json")
	a, _, _ := s.ListObjectsRecursive(t.Context(), coordinationPending, "", 100)
	notice := coordinationMap(coordinationMap(x, "task_notifications"), "assigned")
	if len(a) != 0 || notice["error"] != roomAdmissionError {
		t.Fatal("short outage", notice)
	}
	notice["updated_at"] = time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
	putTask(s, k+taskPlanExecutionID("alpha", "main", "A")+"/meta.json", x)
	for range 3 {
		h.recoverTaskNotifications(t.Context())
	}
	a, _, _ = s.ListObjectsRecursive(t.Context(), coordinationPending, "", 100)
	main, _ := h.coordination.read(t.Context(), k+"main/meta.json")
	node := main["tasks"].([]any)[0].(map[string]any)
	if len(a) != 1 || !currentInspection(main, admissionID(main, node)) {
		t.Fatalf("missing private inspection: %d %v %v", len(a), main["status"], node)
	}
	m.joinBlocked = ""
	h.recoverTaskNotifications(t.Context())
	a, _, _ = s.ListObjectsRecursive(t.Context(), coordinationPending, "", 100)
	main, _ = h.coordination.read(t.Context(), k+"main/meta.json")
	if len(a) != 2 || currentInspection(main, admissionID(main, node)) {
		t.Fatalf("stale inspection or incorrect outbox %d", len(a))
	}
}
func TestProgressWindowPrivateDelivery(t *testing.T) {
	h, s, l, _ := taskPlanFixtureWithStatus(t, true)
	ctx := t.Context()
	if r := callPlan(h, l, planRequest()); r.Code != 200 {
		t.Fatal(r.Code)
	}
	k := "teams/alpha/shared/tasks/main/meta.json"
	m, _ := h.coordination.read(ctx, k)
	node := m["tasks"].([]any)[0].(map[string]any)
	key := "teams/alpha/shared/tasks/" + node["task_id"].(string) + "/meta.json"
	ch, _ := h.coordination.read(ctx, key)
	node["status"] = "blocked"
	node["review_id"] = "review"
	node["submission_id"] = "candidate"
	ch["status"] = "blocked"
	ch["submission_id"] = "candidate"
	ch["reviewed_at"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
	ch["task_review"] = map[string]any{"id": "review", "status": "blocked", "accepted": false, "submissionId": "candidate"}
	putTask(s, key, ch)
	putTask(s, k, m)
	b, _ := s.GetObject(ctx, k)
	h.recoverLeaderFollowup(ctx, k, b, time.Now())
	m, _ = h.coordination.read(ctx, k)
	id := coordinationMap(coordinationMap(m, "task_notifications"), "followup-review")["event_id"].(string)
	b, _ = s.GetObject(ctx, coordinationPending+id+".json")
	var d coordinationDelivery
	json.Unmarshal(b, &d)
	d.NativeID = "matrix:$delivery"
	d.MatrixEventID = "$delivery"
	d.Status = "running"
	d.HandoffCheckAt = time.Now().Add(-time.Hour)
	h.coordination.advance(ctx, &d, func() error { return nil })
	if d.Status != "queued" || d.Replays != 1 || len(d.PreviousNativeIDs) != 1 {
		t.Fatalf("lost inspection: %s %s", d.Status, d.Error)
	}
	d.Status = "running"
	d.NativeID = "matrix:$new"
	d.MatrixEventID = "$new"
	d.HandoffCheckAt = time.Now().Add(-time.Hour)
	inbox := "agents/lead-runtime/runtime/matrix/events/" + service.WorkerMatrixEventKey(d.Event.RoomID, d.MatrixEventID) + ".json"
	entry := map[string]any{"schema_version": 1, "kind": "WorkerMatrixEvent", "member_prefix": "agents/lead-runtime", "room_id": d.Event.RoomID, "event_id": d.MatrixEventID, "intent": "message", "execution": taskExecution{State: "active"}}
	putTaskRecord(s, inbox, entry)
	h.coordination.advance(ctx, &d, func() error { return nil })
	if d.Status != "running" || d.Replays != 1 {
		t.Fatal("active inspection replayed")
	}
	entry["execution"] = taskExecution{State: "completed"}
	putTaskRecord(s, inbox, entry)
	d.HandoffCheckAt = time.Now().Add(-time.Hour)
	h.coordination.advance(ctx, &d, func() error { return nil })
	if d.Status != "completed" {
		t.Fatalf("receipt ignored %s %s", d.Status, d.Error)
	}
}
func TestProgressWindowDormantControl(t *testing.T) {
	h, s, d := pendingReview(t)
	d.HandoffCheckAt = time.Now().Add(-24 * time.Hour)
	key := "agents/lead-runtime/runtime/matrix/events/" + service.WorkerMatrixEventKey(d.Event.RoomID, d.MatrixEventID) + ".json"
	putTaskRecord(s, key, map[string]any{"schema_version": 1, "kind": "WorkerMatrixEvent", "member_prefix": "agents/lead-runtime", "room_id": d.Event.RoomID, "event_id": d.MatrixEventID, "intent": "control"})
	h.advance(t.Context(), &d, func() error { return nil })
	if d.Status != "running" || d.Inbox == nil {
		t.Fatal("no grace period")
	}
	b, _ := json.Marshal(d)
	d = coordinationDelivery{}
	json.Unmarshal(b, &d)
	d.Inbox.Since = time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
	d.HandoffCheckAt = time.Now().Add(-time.Minute)
	h.advance(t.Context(), &d, func() error { return nil })
	if d.Status != "queued" || d.Replays != 1 {
		t.Fatalf("orphan not recovered %s %s", d.Status, d.Error)
	}
}
func TestProgressWindowSecondQuietWindow(t *testing.T) {
	h, s, l, _ := taskPlanFixture(t)
	if r := callPlan(h, l, planRequest()); r.Code != 200 {
		t.Fatal(r.Code)
	}
	key := "teams/alpha/shared/tasks/" + taskPlanExecutionID("alpha", "main", "A") + "/meta.json"
	n, _ := h.coordination.read(t.Context(), key)
	n["status"] = "in_progress"
	now := time.Now()
	run := taskExecution{State: "active", Generation: 3, ClaimedAt: now.Add(-time.Hour).Format(time.RFC3339), Checkpoint: &taskCheckpoint{SavedAt: now.Add(-20 * time.Minute).Format(time.RFC3339)}}
	n["history"] = []any{map[string]any{"action": "ack_task", "ts": run.ClaimedAt}}
	mk := "teams/alpha/shared/tasks/main/meta.json"
	main, _ := h.coordination.read(t.Context(), mk)
	main["status"] = "in_progress"
	putTask(s, mk, main)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			fmt.Fprintf(w, `{"chunk":[{"type":"m.room.message","sender":"@worker:test","origin_server_ts":%d,"content":{"org.agentteams.run":{"run_id":"task:alpha:%s:3","blocks":[{"type":"tool_call","status":"running"}]}}}]}`, now.UnixMilli(), n["task_id"])
			return
		}
		calls++
		fmt.Fprint(w, `{"event_id":"$notice"}`)
	}))
	defer srv.Close()
	h.coordination.deps.MatrixConfig.ServerURL = srv.URL
	n["execution"] = run
	coordinationMap(n, "task_notifications")[stallCheckKind] = taskNotificationIntent{Status: "queued", CheckedGeneration: 3, UpdatedAt: now.Add(-40 * time.Minute).Format(time.RFC3339)}
	putTask(s, key, n)
	body, _ := s.GetObject(t.Context(), key)
	var raw map[string]json.RawMessage
	json.Unmarshal(body, &raw)
	var intents map[string]taskNotificationIntent
	json.Unmarshal(raw["task_notifications"], &intents)
	done := h.checkStalledExecution(t.Context(), key, body, raw, intents, now)
	h.recoverTaskNotifications(t.Context())
	after, _ := h.coordination.read(t.Context(), key)
	if calls != 1 || !done || stalledIssue(after, run) == nil {
		t.Fatalf("second stall %d settled %v", calls, done)
	}
}
func TestProgressWindowToolChurn(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour).Format(time.RFC3339Nano)
	run := taskExecution{Checkpoint: &taskCheckpoint{SavedAt: old}}
	op := &taskOperation{ID: "tools:1", Evidence: `[{"id":"one","name":"poll","arguments_sha256":"abc"}]`}
	for i := 0; i < 5; i++ {
		stamp := now.Format(time.RFC3339Nano)
		if i == 0 {
			stamp = old
		}
		cp := &taskCheckpoint{SavedAt: stamp, outcome: toolOutcome(op, []byte(fmt.Sprintf(`{"results":[{"id":"%d","status":"ok","content":"10%%"}]}`, i)))}
		run.observeCheckpoint(cp)
		run.Checkpoint = cp
	}
	if run.Progress.Evidence == "" || !progressDue(run.progressAt(), now, executionQuietWindow) {
		t.Fatal("empty polls reset stall clock")
	}
	run.observeCheckpoint(&taskCheckpoint{SavedAt: now.Format(time.RFC3339Nano), outcome: toolOutcome(op, []byte(`{"results":[{"id":"6","status":"ok","content":"30%"}]}`))})
	if progressDue(run.progressAt(), now, executionQuietWindow) {
		t.Fatal("real progress ignored")
	}
}
