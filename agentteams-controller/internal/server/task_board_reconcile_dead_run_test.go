package server

import (
	"strings"
	"testing"
	"time"
)

// taskPlanNodeByID returns the plan node that owns the given execution id.
func taskPlanNodeByID(main map[string]any, id string) map[string]any {
	nodes, _ := main["tasks"].([]any)
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		if node != nil && coordinationString(node, "task_id") == id {
			return node
		}
	}
	return nil
}

// Gap 1 (dead run / zombie execution): a run generation that died without a
// submission must not keep its board node "in_progress" forever. The controller
// has to surface the execution as an explicit terminal blocker with an
// actionable reason instead of a silent zombie.
func TestTaskBoardReconcileBlocksDeadRunWithoutSubmission(t *testing.T) {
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
	// The worker acknowledged the task, then its run was killed (SIGTERM, exit
	// 143) and a new generation started; that generation never submitted.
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
	if node == nil || coordinationString(node, "status") != "blocked" {
		t.Fatalf("dead run kept its node running: %+v", node)
	}
	if reason := coordinationString(node, "board_reason"); !strings.Contains(reason, "retired") {
		t.Fatalf("dead run lost its actionable reason: %+v", node)
	}
}

// A live generation that is still making progress must not be disturbed.
func TestTaskBoardReconcileLeavesLiveRunRunning(t *testing.T) {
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
	if node := taskPlanNodeByID(main, id); node != nil && coordinationString(node, "status") == "blocked" {
		t.Fatalf("live run was disturbed: %+v", node)
	}
}
