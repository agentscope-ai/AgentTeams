package server

import (
	"encoding/json"
	"strings"
	"testing"
)

// Gap 2 regression: projecting a BLOCKED submission to the terminal node status
// "blocked" must not swallow the candidate identity the Leader decision uses.
// After a board sweep has already reconciled the node, the Leader must still be
// able to record the accept/replace decision (mainProjection "applied") and the
// replacement execution must be created. Without carrying submission_id onto
// the reconciled node, projectTaskOutcome rejects the decision and the main task
// stalls forever in "pending".
func TestTaskBoardReconcileKeepsBlockedDecisionApplicable(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatalf("plan: %d %s", w.Code, w.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	submission := submitPlannedCandidate(t, h, store, id, "worker-cr", "Blocked candidate bytes", "BLOCKED")

	// A board sweep (plan/review/handoff/notification recovery) runs while the
	// BLOCKED submission waits for the human Leader, which is the normal case.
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
		t.Fatalf("BLOCKED submission did not reach the terminal blocked status: %+v", node)
	}
	if coordinationString(node, "submission_id") != submission {
		t.Fatalf("reconciled blocked node lost the candidate identity: %+v", node)
	}

	// The Leader's replacement decision must still project onto the main task.
	w := rejectWithReplacement(h, leader, id, submission, "Provide the missing channel and retry")
	var receipt struct {
		ReplacementTaskID string `json:"replacementTaskId"`
		MainProjection    string `json:"mainProjection"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt.MainProjection != "applied" || receipt.ReplacementTaskID == "" {
		t.Fatalf("Leader decision lost after board sweep: %d %s", w.Code, w.Body.String())
	}
	replacement, err := h.coordination.read(t.Context(), "teams/alpha/shared/tasks/"+receipt.ReplacementTaskID+"/meta.json")
	if err != nil || replacement["status"] != "assigned" || replacement["revision_of"] != id {
		t.Fatalf("replacement execution was not created: %+v err=%v", replacement, err)
	}
	if !strings.Contains(coordinationString(replacement, "spec"), "missing channel") {
		t.Fatalf("replacement lost the correction requirements: %+v", replacement)
	}
}
