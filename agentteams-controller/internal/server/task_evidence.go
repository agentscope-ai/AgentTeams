package server

import (
	"context"
	"path"
	"time"
)

// A completed sibling can change a proposal before the whole plan is ready.
// Its relevance is a Leader decision. Bind the check to immutable submissions.
func evidenceID(main map[string]any, target, submission string) string {
	nodes, _ := main["tasks"].([]any)
	results := map[string]string{}
	found := false
	for _, v := range nodes {
		n, _ := v.(map[string]any)
		id := coordinationString(n, "task_id")
		if id == target {
			found = n["decision_class"] == "r1" && (n["status"] == "in_progress" || n["status"] == "submitted")
		} else if n["status"] == "completed" && coordinationString(n, "submission_id") != "" {
			results[id] = coordinationString(n, "submission_id")
		}
	}
	if !found || len(results) == 0 || submission == "" {
		return ""
	}
	return followupPrefix + "evidence-" + canonicalNativeHash([]any{"reports", target, submission, results})[:32]
}

func (h *TaskHandler) newerEvidence(ctx context.Context, key string, main, proposal map[string]any) []string {
	at, err := time.Parse(time.RFC3339Nano, coordinationString(proposal, "submitted_at"))
	if err != nil || humanReviewState(proposal) != "pending" || !taskReviewMembership(main, proposal) || proposal["task_cancellation"] != nil {
		return nil
	}
	var reports []string
	matches := func(child map[string]any) bool {
		return child["main_task_id"] == main["task_id"] && child["team_id"] == main["team_id"] && child["room_id"] == main["room_id"] && child["task_plan_id"] == coordinationMap(main, "task_plan")["id"]
	}
	if !matches(proposal) {
		return nil
	}
	nodes, _ := main["tasks"].([]any)
	for _, v := range nodes {
		n, _ := v.(map[string]any)
		id := coordinationString(n, "task_id")
		if n["status"] != "completed" || !isSafeTaskID(id) {
			continue
		}
		result, err := h.coordination.read(ctx, path.Join(path.Dir(path.Dir(key)), id, "meta.json"))
		if err != nil {
			return nil
		}
		if !matches(result) || result["task_id"] != id || result["submission_id"] != n["submission_id"] || result["assigned_to"] != n["assigned_to"] || !taskResultCompleted(result) {
			continue
		}
		if when, err := time.Parse(time.RFC3339Nano, coordinationString(result, "submitted_at")); err == nil && when.After(at) {
			reports = append(reports, id)
		}
	}
	return reports
}

func supersedeApproval(task map[string]any) {
	records, _ := task["attention"].([]any)
	for _, v := range records {
		r, _ := v.(map[string]any)
		if r["kind"] == "approval" && r["resolved"] != true && coordinationString(task, "submission_id") != "" && r["submissionId"] == task["submission_id"] {
			r["resolved"], r["resolvedVia"], r["resolvedAt"] = true, "superseded", task["reviewed_at"]
		}
	}
}
