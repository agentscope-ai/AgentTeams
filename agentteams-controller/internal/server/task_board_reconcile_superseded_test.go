package server

import (
	"strings"
	"testing"
	"time"
)

// Gap 3 (superseded revision/replacement copies): a revision/rework copy left
// behind by a replacement whose run died without a submission is a superseded
// duplicate. It must be settled to the terminal "cancelled" status so it can
// never be reported as planned/in_progress on the board.
func TestTaskBoardReconcileCancelsSupersededCopy(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatalf("plan: %d %s", w.Code, w.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	childKey := "teams/alpha/shared/tasks/" + id + "/meta.json"
	child, err := h.coordination.read(t.Context(), childKey)
	if err != nil {
		t.Fatal(err)
	}
	// A replacement turned this execution into a revision copy of an archived
	// attempt, then its run died without a submission.
	child["revision_of"] = "exec-original"
	child["status"] = "in_progress"
	child["execution"] = map[string]any{
		"generation":   2,
		"instance_id":  "instance-1",
		"process_id":   "process-2",
		"state":        "active",
		"retired_runs": []any{map[string]any{"generation": 1, "kind": "failed", "reason": "exit 143"}},
	}
	child["history"] = []any{map[string]any{"op": "ack_task", "ts": "2020-01-01T00:00:00Z"}}
	putTask(store, childKey, child)

	mainKey := "teams/alpha/shared/tasks/main/meta.json"
	if err := h.reconcileTaskPlan(t.Context(), mainKey); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	main, err := h.coordination.read(t.Context(), mainKey)
	if err != nil {
		t.Fatal(err)
	}
	node := taskPlanNodeByID(main, id)
	if node == nil || coordinationString(node, "status") != "cancelled" {
		t.Fatalf("superseded copy stayed on the board: %+v", node)
	}
	if reason := coordinationString(node, "board_reason"); !strings.Contains(reason, "superseded revision copy") {
		t.Fatalf("superseded copy lost its actionable reason: %+v", node)
	}
}

// A revision copy whose run is still alive must be left untouched.
func TestTaskBoardReconcileLeavesLiveSupersededCopyRunning(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatalf("plan: %d %s", w.Code, w.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	childKey := "teams/alpha/shared/tasks/" + id + "/meta.json"
	child, err := h.coordination.read(t.Context(), childKey)
	if err != nil {
		t.Fatal(err)
	}
	child["revision_of"] = "exec-original"
	child["status"] = "in_progress"
	child["execution"] = map[string]any{
		"generation":   2,
		"instance_id":  "instance-1",
		"process_id":   "process-2",
		"state":        "active",
		"retired_runs": []any{map[string]any{"generation": 1, "kind": "failed", "reason": "exit 143"}},
	}
	child["history"] = []any{map[string]any{"op": "checkpoint", "ts": time.Now().UTC().Format(time.RFC3339)}}
	putTask(store, childKey, child)

	mainKey := "teams/alpha/shared/tasks/main/meta.json"
	if err := h.reconcileTaskPlan(t.Context(), mainKey); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	main, err := h.coordination.read(t.Context(), mainKey)
	if err != nil {
		t.Fatal(err)
	}
	if node := taskPlanNodeByID(main, id); node != nil && coordinationString(node, "status") == "cancelled" {
		t.Fatalf("live superseded copy was cancelled: %+v", node)
	}
}
