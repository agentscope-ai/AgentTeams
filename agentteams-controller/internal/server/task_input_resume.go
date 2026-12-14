package server

import (
	"context"
	"encoding/json"
	"path"
	"time"
)

func readyInputVersion(files []taskFileResource, name string) string {
	for _, f := range files {
		if f.Name == name && !f.Sensitive && f.Size > 0 {
			return f.Version
		}
	}
	return ""
}

func inputResumeAllowed(task map[string]any) bool {
	if task["task_deleting"] == true || task["task_cancellation"] != nil || task["decision_class"] == "r1" || task["decisionClass"] == "r1" {
		return false
	}
	if task["attention"] != nil {
		records, ok := task["attention"].([]any)
		if !ok {
			return false
		}
		for _, v := range records {
			a, ok := v.(map[string]any)
			if !ok || a["resolved"] != true || a["decision"] == "rejected" {
				return false
			}
		}
	}
	return true
}

// Only an explicit conditional Leader decision can schedule work. Never infer
// authorization from a report, filename in chat, or the persist setting.
func (h *ProjectHandler) resumeBlockedInput(ctx context.Context, key string, body []byte, child map[string]any, review taskReview) {
	id := coordinationString(child, "main_task_id")
	strict, ok := h.oss.(conditionalWriter)
	if !ok || !isSafeTaskID(id) || review.ResumeInput == "" || review.ReplacementSpec != "" ||
		review.Accepted || review.Status != "blocked" || child["status"] != "blocked" ||
		child["result_status"] != "BLOCKED" || child["submission_id"] != review.SubmissionID ||
		child["task_id"] != path.Base(path.Dir(key)) || !inputResumeAllowed(child) {
		return
	}
	mainKey := path.Join(path.Dir(path.Dir(key)), id, "meta.json")
	main, plan, _, data, err := h.readTaskPlan(ctx, mainKey, coordinationString(child, "task_plan_id"))
	if err != nil || plan.ID != child["task_plan_id"] || plan.ActorName == "" || review.Actor != "leader:"+plan.ActorName ||
		review.ResumeRound != coordinationString(main, "task_correction_id") || main["status"] != "in_progress" || !inputResumeAllowed(main) || validateTaskReplacement(main, child) != nil {
		return
	}
	if status, _ := h.taskExecutionAdmissionFailure(ctx, key, child); status != 0 {
		return
	}
	if status, _ := h.taskExecutionAdmissionFailure(ctx, mainKey, main); status != 0 {
		return
	}
	nodes, _ := main["tasks"].([]any)
	matched := false
	for _, item := range nodes {
		n, _ := item.(map[string]any)
		if n["task_id"] == child["task_id"] {
			matched = n["status"] == "blocked" && n["review_id"] == review.ID && n["submission_id"] == review.SubmissionID
		} else if n["assigned_to"] == child["assigned_to"] && (n["status"] == "assigned" || n["status"] == "in_progress" || n["status"] == "submitted") {
			return
		}
	}
	prefix := mainInputPrefix(data, candidateTeam(mainKey), id)
	if !matched || prefix == "" {
		return
	}
	files, err := h.mainInputFiles(ctx, prefix)
	version := readyInputVersion(files, review.ResumeInput)
	if err != nil || version == "" {
		return
	}
	// Do not loop when the same bytes still fail after a retry.
	if prev := coordinationString(child, "revision_of"); prev != "" {
		if !isSafeTaskID(prev) {
			return
		}
		b, e := h.oss.GetObject(ctx, path.Join(path.Dir(path.Dir(key)), prev, "meta.json"))
		var base struct {
			Review taskReview `json:"task_review"`
		}
		if e != nil || json.Unmarshal(b, &base) != nil || (base.Review.ResumeInput == review.ResumeInput && base.Review.ResumeVersion == version) {
			return
		}
	}
	child["blocked_review"] = child["task_review"]
	review.ResumeVersion = version
	review.ReplacementSpec = "The required main attachment is now available. Retry the original assignment with the prepared input."
	review.ID = canonicalNativeHash([]string{"resume-input", review.ID, version})
	review.RunID = ""
	child["task_review"] = review
	child["review"] = map[string]any{"verdict": "fail", "reviewer": review.Actor, "note": review.Note, "submission_id": review.SubmissionID, "review_id": review.ID}
	child["reviewed_at"] = time.Now().UTC().Format(time.RFC3339)
	if applyTaskReplacement(main, child, review) != nil {
		return
	}
	preview, _ := json.Marshal(main)
	next, err := json.Marshal(child)
	if err != nil || len(next) > taskMetaCommitMaxBytes || len(preview) > taskMetaCommitMaxBytes {
		return
	}
	// A racing manual review wins its CAS. A crash after the write is repaired
	// by the ordinary review projection on the next notification scan.
	if strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)) == nil {
		h.projectTaskReview(ctx, key, child, review)
	}
}
