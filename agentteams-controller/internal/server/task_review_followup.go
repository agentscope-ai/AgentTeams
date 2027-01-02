package server

import (
	"context"
	"encoding/json"
	"path"
	"time"
)

// A transport receipt does not settle a submission. Reconcile from the current
// candidate after normal delivery has finished, independently of sibling order.
func (h *TaskHandler) inspectUnsettledReview(ctx context.Context, key string, body []byte, now time.Time) {
	var child map[string]any
	if h.coordination == nil || json.Unmarshal(body, &child) != nil || child["task_kind"] != "execution" || child["status"] != "submitted" || child["task_revision"] != nil || child["task_cancellation"] != nil || child["task_deleting"] == true {
		return
	}
	id, mainID, sub := coordinationString(child, "task_id"), coordinationString(child, "main_task_id"), coordinationString(child, "submission_id")
	if !isSafeTaskID(id) || !isSafeTaskID(mainID) || sub == "" || key != "teams/"+candidateTeam(key)+"/shared/tasks/"+id+"/meta.json" || child["team_id"] != candidateTeam(key) {
		return
	}
	if humanReviewState(child) == "pending" {
		return
	}
	submitted := coordinationMap(coordinationMap(child, "task_notifications"), "submitted")
	eventID := coordinationString(submitted, "event_id")
	if submitted["status"] != "queued" || len(eventID) != 32 || !isSafeTaskID(eventID) {
		return
	}
	raw, err := h.oss.GetObject(ctx, coordinationDone+eventID+".json")
	var d coordinationDelivery
	if err != nil || json.Unmarshal(raw, &d) != nil || (d.Status != "failed" && d.Status != "completed" && d.Status != "ignored") {
		return
	}
	e := d.Event
	if e.ID != eventID || e.Protocol != "task/v1" || e.Kind != "task_submitted" || e.TaskID != id || e.MainTaskID != mainID || e.SubmissionID != sub || e.RoomID != child["room_id"] {
		return
	}
	at, err := time.Parse(time.RFC3339Nano, coordinationString(child, "submitted_at"))
	if err != nil || at.After(now.Add(-followupGrace)) || d.Created.After(now.Add(-followupGrace)) || d.DeliveredAt.After(now.Add(-followupGrace)) {
		return
	}
	mainKey := path.Join(path.Dir(path.Dir(key)), mainID, "meta.json")
	snapshot, err := h.oss.GetObject(ctx, mainKey)
	if err != nil {
		return
	}
	h.inspectPlanReview(ctx, mainKey, snapshot, now, "", child)
}

// A later handoff can resolve the original goal. Reconsider once for each
// distinct set of accepted results, never on a timer alone.
func reviewFollowupID(main map[string]any, target, submission, receipt string) string {
	nodes, _ := main["tasks"].([]any)
	results := map[string]string{}
	found := false
	for _, item := range nodes {
		n, _ := item.(map[string]any)
		id := coordinationString(n, "task_id")
		if id == target {
			found = (n["status"] == "in_progress" || n["status"] == "assigned" || n["status"] == "submitted") && (n["submission_id"] == nil || n["submission_id"] == submission)
		} else if n["status"] == "completed" {
			results[id] = coordinationString(n, "submission_id")
		}
	}
	if !found || submission == "" || receipt == "" {
		return ""
	}
	return followupPrefix + "review-" + canonicalNativeHash([]any{target, submission, receipt, coordinationString(main, "task_correction_id"), results})[:32]
}
