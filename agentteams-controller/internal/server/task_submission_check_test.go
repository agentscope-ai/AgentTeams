package server

import (
	"encoding/json"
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
	cp.SavedAt = time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339)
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
}
