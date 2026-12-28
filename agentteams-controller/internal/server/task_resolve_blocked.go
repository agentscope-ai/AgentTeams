package server

// A main-plan amendment may have created a separate continuation. Require
// an explicit link from the owning Leader. Neither matching titles nor a
// successful sibling alone establishes that it covers the rejected work.
func resolveBlockedAttempt(main, old, next map[string]any, note, actor string) bool {
	id, to := coordinationString(old, "task_id"), coordinationString(next, "task_id")
	plan := coordinationMap(main, "task_plan")
	if !isSafeTaskID(id) || (next != nil && !isSafeTaskID(to)) || id == to || main["task_kind"] != "main" || main["status"] != "in_progress" || !inputResumeAllowed(main) || coordinationString(plan, "id") == "" || note == "" || actor == "" {
		return false
	}
	checks := []map[string]any{old}
	if next != nil {
		checks = append(checks, next)
	}
	for _, c := range checks {
		if c["task_kind"] != "execution" || c["task_plan_id"] != plan["id"] || c["main_task_id"] != main["task_id"] || !taskReviewMembership(main, c) || !inputResumeAllowed(c) {
			return false
		}
	}
	review := coordinationMap(old, "task_review")
	status := coordinationString(old, "status")
	isBlocked := status == "blocked" && old["result_status"] == "BLOCKED"
	isRevision := status == "revision" && old["result_status"] == "REVISION_NEEDED" &&
		next != nil && coordinationString(old, "submission_id") != "" && coordinationString(next, "submission_id") != "" &&
		review["replacementNodes"] == nil && coordinationString(review, "resumeInput") == ""
	if (!isBlocked && !isRevision) || review["status"] != status || review["accepted"] != false || coordinationString(review, "id") == "" || review["submissionId"] != old["submission_id"] || coordinationString(review, "replacementSpec") != "" || (next != nil && (!taskResultCompleted(next) || !taskReviewCanAcceptResult(coordinationString(next, "result_status")))) {
		return false
	}
	nodes, _ := main["tasks"].([]any)
	active := make([]any, 0, len(nodes))
	attempts := coordinationMap(main, "task_attempts")
	if attempts == nil {
		attempts = map[string]any{}
	}
	if attempts[id] != nil {
		return false
	}
	var blocked map[string]any
	completed := false
	for _, item := range nodes {
		n, _ := item.(map[string]any)
		if n["task_id"] == id {
			if blocked != nil || n["status"] != status || n["review_id"] != review["id"] || n["submission_id"] != old["submission_id"] || !inputResumeAllowed(n) {
				return false
			}
			blocked = n
			continue
		}
		if n["parent_task_id"] == id {
			return false
		}
		deps, ok := n["depends_on"].([]any)
		if !ok && n["depends_on"] != nil {
			return false
		}
		for _, dep := range deps {
			if dep == id && n["status"] != "planned" {
				return false
			}
		}
		if n["task_id"] == to {
			if completed || n["status"] != "completed" || n["submission_id"] != next["submission_id"] || !inputResumeAllowed(n) {
				return false
			}
			completed = true
		}
		active = append(active, item)
	}
	if (!completed && next != nil) || blocked == nil || len(active) == 0 {
		return false
	}
	// Only planned consumers can be rewired. A cancelled step contributes
	// no artifacts. Its consumers retain the original prerequisites.
	upstream, ok := blocked["depends_on"].([]any)
	if !ok && blocked["depends_on"] != nil {
		return false
	}
	if next != nil {
		upstream = []any{to}
	}
	for _, item := range active {
		n := item.(map[string]any)
		deps, _ := n["depends_on"].([]any)
		var updated []any
		for _, dep := range deps {
			if dep != id {
				updated = append(updated, dep)
				continue
			}
			updated = append(updated, upstream...)
		}
		if len(deps) > 0 {
			seen := map[string]bool{}
			unique := []string{}
			for _, dep := range updated {
				ref, ok := dep.(string)
				if !ok || !isSafeTaskID(ref) || ref == n["task_id"] || ref == id {
					return false
				}
				if !seen[ref] {
					seen[ref] = true
					unique = append(unique, ref)
				}
			}
			n["depends_on"] = unique
		}
	}
	blocked["resolved_by"], blocked["resolution_note"], blocked["resolved_by_actor"] = to, note, actor
	if next == nil {
		blocked["status"] = "cancelled"
		to = "cancelled"
	} else {
		blocked["rework_to"] = to
	}
	attempts[id] = blocked
	main["tasks"], main["task_attempts"] = active, attempts
	appendTaskOperationHistory(main, "in_progress", "in_progress", "resolve_"+status+": "+id+" -> "+to, actor)
	if coordinationReady(main) {
		recordReadyNotice(main, next, nil)
	}
	return true
}
