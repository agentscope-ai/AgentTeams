package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestHandoffMatrixWireCompactForLargeSpec(t *testing.T) {
	e := f044LargeHandoffEvent()
	e.Tasks[0].Spec = strings.Repeat("S", 59299)
	content := fitMatrixNotification(e, coordinationMatrixNotification(e, map[string]any{}))
	data, _ := json.Marshal(content)
	if len(data) >= matrixPDULimitBytes {
		t.Fatalf("handoff wire=%d bytes, PDU limit=%d", len(data), matrixPDULimitBytes)
	}
	if strings.Contains(string(data), "SSSSSSSSSS") {
		t.Fatal("full task spec leaked into the compact Matrix wire")
	}
	wire := coordinationMap(content, "org.agentteams.coordination")
	if _, ok := wire["input"]; ok {
		t.Fatal("compact wire must not carry input")
	}
	if body, _ := content["body"].(string); !strings.Contains(body, "main-1") {
		t.Fatalf("handoff body lost task id: %q", body)
	}
	receipt, _ := json.Marshal(coordinationPayload(e))
	if !strings.Contains(string(receipt), "SSSSSSSSSS") {
		t.Fatal("receipt payload lost the full spec; canonical runtime input would be incomplete")
	}
}

func TestTaskNotificationStateReflectsOutboxOutcome(t *testing.T) {
	h, store := taskCreateFixture(t)
	ctx := context.Background()
	key := "teams/alpha/shared/tasks/task-state/meta.json"
	seed := func(status string) {
		task := map[string]any{"task_notifications": map[string]any{"handoff": map[string]any{
			"status": status, "event_id": "evt-state",
			"event": map[string]any{"kind": "handoff", "tasks": []any{map[string]any{"taskId": "task-state"}}},
		}}}
		data, _ := json.Marshal(task)
		if err := store.PutObject(ctx, key, data); err != nil {
			t.Fatal(err)
		}
	}
	event := coordinationEvent{Kind: "handoff", Protocol: "task/v1", ID: "evt-state", StorageTeam: "alpha", MainTaskID: "task-state", Tasks: []mainTaskRequest{{TaskID: "task-state"}}}
	readIntent := func() taskNotificationIntent {
		body, err := store.GetObject(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		var task map[string]json.RawMessage
		var intents map[string]taskNotificationIntent
		if json.Unmarshal(body, &task) != nil || json.Unmarshal(task["task_notifications"], &intents) != nil {
			t.Fatal("invalid task meta")
		}
		return intents["handoff"]
	}
	seed("queued")
	h.updateTaskNotificationState(ctx, event, "failed", "Matrix PDU rejected")
	intent := readIntent()
	if intent.Status != "failed" || intent.Error != "Matrix PDU rejected" || intent.UpdatedAt == "" {
		t.Fatalf("failed handoff state was not recorded: %+v", intent)
	}
	status := h.flushTaskNotification(ctx, key, "handoff")
	if status.Status != "failed" || status.Error != "Matrix PDU rejected" {
		t.Fatalf("flush must surface failed handoff instead of re-queueing: %+v", status)
	}
	h.updateTaskNotificationState(ctx, event, "delivered", "")
	if again := readIntent(); again.Status != "failed" {
		t.Fatalf("a late success must not overwrite a recorded failure: %+v", again)
	}
	seed("queued")
	h.updateTaskNotificationState(ctx, event, "delivered", "")
	if delivered := readIntent(); delivered.Status != "delivered" || delivered.Error != "" {
		t.Fatalf("delivered handoff state was not recorded: %+v", delivered)
	}
	if status := h.flushTaskNotification(ctx, key, "handoff"); status.Status != "delivered" || status.Error != "" {
		t.Fatalf("flush must report delivered without re-queueing: %+v", status)
	}
}

func TestMatrixHandoffRetryKeepsIntentDeliverable(t *testing.T) {
	h, store, d := pendingHandoff(t)
	d.NativeID, d.MatrixEventID, d.Status = "", "", "queued"
	p := &ProjectHandler{coordination: h, oss: store}
	h.taskNotifications = p
	const key = "teams/alpha/shared/tasks/main/meta.json"
	putProject(store, key, map[string]any{
		"task_id": "main", "task_kind": "main", "status": "planned",
		"task_notifications": map[string]any{"handoff": map[string]any{"status": "queued", "event_id": d.Event.ID}},
	})
	read := func() taskNotificationIntent {
		t.Helper()
		var task struct {
			Notifications map[string]taskNotificationIntent `json:"task_notifications"`
		}
		body, err := store.GetObject(t.Context(), key)
		if err != nil || json.Unmarshal(body, &task) != nil {
			t.Fatalf("read task: %s %v", body, err)
		}
		return task.Notifications["handoff"]
	}
	attempts := 0
	taskCreateSourceServer(t, p, func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"event_id": "$retry"})
	})
	h.advance(t.Context(), &d, func() error { return nil })
	if got := read(); d.FailureKind != "retry" || got.Status != "queued" {
		t.Fatalf("transient error: %s, intent=%+v", d.Error, got)
	}
	h.advance(t.Context(), &d, func() error { return nil })
	if got := read(); d.NativeID != "matrix:$retry" || got.Status != "delivered" || got.Error != "" {
		t.Fatalf("retry: %s, intent=%+v", d.NativeID, got)
	}
}
