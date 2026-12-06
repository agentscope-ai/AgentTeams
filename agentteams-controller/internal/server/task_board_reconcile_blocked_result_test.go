package server

import (
	"strings"
	"testing"
)

// Gap 2 (BLOCKED is terminal for the node): a submission with resultStatus
// BLOCKED waits on an owner/Leader decision and must move the node to the
// terminal "blocked" status instead of leaving it "in_progress".
func TestTaskBoardReconcileBlocksSubmittedBlockedResult(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatalf("plan: %d %s", w.Code, w.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	submitPlannedCandidate(t, h, store, id, "worker-cr", "Blocked candidate bytes", "BLOCKED")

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
		t.Fatalf("BLOCKED submission left the node running: %+v", node)
	}
	if reason := coordinationString(node, "board_reason"); !strings.Contains(reason, "BLOCKED") {
		t.Fatalf("blocked node lost its actionable reason: %+v", node)
	}
}

// A node whose execution is still running normally must not be forced to
// "blocked".
func TestTaskBoardReconcileKeepsRunningSubmissionNodeRunning(t *testing.T) {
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
	child["result_status"] = "SUCCESS"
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
		t.Fatalf("a running node was forced blocked: %+v", node)
	}
}
