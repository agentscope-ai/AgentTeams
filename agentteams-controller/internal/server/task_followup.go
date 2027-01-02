package server

import (
	"context"
	"encoding/json"
	"log"
	"path"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// Share the private task_persist transport, never its user-owned watch.
// One receipt per immutable review survives restarts and competing scans.
const roomAdmissionError = "Worker could not join the task room"

func admissionID(main, n map[string]any) string {
	return followupPrefix + "room-" + canonicalNativeHash([]any{n["task_id"], coordinationMap(main, "task_plan")["id"]})[:24]
}
func admissionPending(main, n, child map[string]any, now time.Time) bool {
	a := coordinationMap(coordinationMap(child, "task_notifications"), "assigned")
	return inputResumeAllowed(n) && inputResumeAllowed(child) && child["status"] == "prepared" && n["status"] == "planned" &&
		child["task_id"] == n["task_id"] && child["main_task_id"] == main["task_id"] && child["assigned_to"] == n["assigned_to"] &&
		child["team_id"] == main["team_id"] && child["room_id"] == main["room_id"] && child["task_plan_id"] == coordinationMap(main, "task_plan")["id"] &&
		coordinationString(child, "notifyTxn") != "" && child["notifyTxn"] == coordinationMap(a, "event")["delivery_id"] && a["status"] == "pending" && a["error"] == roomAdmissionError &&
		progressDue(coordinationString(a, "updated_at"), now, followupGrace)
}

const followupPrefix = "followup-"
const followupGrace = 5 * time.Minute

func ordinaryFollowup(main map[string]any) bool { return inspectionAllowed(main, false) }
func inspectionAllowed(main map[string]any, admission bool) bool {
	plan := coordinationMap(main, "task_plan")
	decision := coordinationString(main, "decision_status")
	return main["task_kind"] == "main" && (main["status"] == "in_progress" || main["status"] == "assigned" || (admission && main["status"] == "planned")) && (main["persist"] == nil || (admission && !persistPaused(main))) &&
		inputResumeAllowed(main) && (decision == "" || decision == "open") &&
		coordinationString(plan, "id") != "" && coordinationString(plan, "actor_name") != "" &&
		coordinationString(main, "room_id") != "" && main["room_id"] == plan["room_id"]
}

func currentInspection(main map[string]any, delivery string) bool {
	if !strings.HasPrefix(delivery, followupPrefix) {
		return persistRunnable(main) && coordinationMap(main, "persist")["delivery"] == delivery
	}
	intent := coordinationMap(coordinationMap(main, "task_notifications"), delivery)
	step := coordinationString(intent, "admission_step")
	reviewStep := coordinationString(intent, "review_step")
	if !inspectionAllowed(main, step != "" || reviewStep != "") {
		return false
	}
	if coordinationMap(intent, "event")["delivery_id"] != delivery || (intent["status"] != "pending" && intent["status"] != "queued") {
		return false
	}
	if reviewStep != "" {
		return delivery == reviewFollowupID(main, reviewStep, coordinationString(intent, "review_submission"), coordinationString(intent, "review_receipt"))
	}
	if target := coordinationString(intent, "evidence_step"); target != "" {
		return delivery == evidenceID(main, target, coordinationString(intent, "evidence_submission"))
	}
	nodes, _ := main["tasks"].([]any)
	for _, item := range nodes {
		n, _ := item.(map[string]any)
		if step != "" {
			if inputResumeAllowed(n) && step == n["task_id"] && n["status"] == "planned" && delivery == admissionID(main, n) {
				return true
			}
			continue
		}
		if inputResumeAllowed(n) && n["status"] == "blocked" && coordinationString(n, "review_id") != "" && delivery == followupPrefix+coordinationString(n, "review_id") {
			return true
		}
	}
	return false
}

func leaderFollowupDue(main, node, child map[string]any, now time.Time) bool {
	review := coordinationMap(child, "task_review")
	at, err := time.Parse(time.RFC3339Nano, coordinationString(child, "reviewed_at"))
	decision := coordinationString(child, "decision_status")
	return inputResumeAllowed(node) && inputResumeAllowed(child) && err == nil && !now.Before(at.Add(followupGrace)) && (decision == "" || decision == "open") &&
		child["assigned_to"] == node["assigned_to"] && child["status"] == "blocked" && child["task_id"] == node["task_id"] && child["main_task_id"] == main["task_id"] &&
		child["team_id"] == main["team_id"] && child["room_id"] == main["room_id"] && child["task_plan_id"] == coordinationMap(main, "task_plan")["id"] &&
		review["id"] == node["review_id"] && review["status"] == "blocked" && review["accepted"] == false &&
		coordinationString(child, "submission_id") != "" && child["submission_id"] == node["submission_id"] && review["submissionId"] == node["submission_id"] &&
		coordinationString(review, "resumeInput") == "" && coordinationString(review, "replacementSpec") == "" && review["replacementNodes"] == nil &&
		child["task_revision"] == nil && child["task_cancellation"] == nil
}

// Called by the existing task recovery scan. No extra storage reads on healthy
// plans. Only the Leader can decide whether an intervention is appropriate.
func (h *TaskHandler) recoverLeaderFollowup(ctx context.Context, key string, body []byte, now time.Time) {
	h.inspectPlan(ctx, key, body, now, "")
}
func (h *TaskHandler) inspectPlan(ctx context.Context, key string, body []byte, now time.Time, step string) {
	h.inspectPlanReview(ctx, key, body, now, step, nil)
}
func (h *TaskHandler) inspectPlanReview(ctx context.Context, key string, body []byte, now time.Time, step string, candidate map[string]any) {
	strict, ok := h.oss.(conditionalWriter)
	if !ok || h.coordination == nil {
		return
	}
	var main map[string]any
	if json.Unmarshal(body, &main) != nil || !inspectionAllowed(main, step != "" || candidate != nil) {
		return
	}
	id := coordinationString(main, "task_id")
	if !isSafeTaskID(id) || key != "teams/"+candidateTeam(key)+"/shared/tasks/"+id+"/meta.json" {
		return
	}
	if candidate != nil && (main["status"] == "planned" || main["task_id"] != candidate["main_task_id"] || main["room_id"] != candidate["room_id"] || main["team_id"] != candidate["team_id"] || coordinationMap(main, "task_plan")["id"] != candidate["task_plan_id"] || !taskReviewMembership(main, candidate)) {
		return
	}
	notices := coordinationMap(main, "task_notifications")
	if notices == nil {
		notices = map[string]any{}
		main["task_notifications"] = notices
	}
	for name, v := range notices {
		if !strings.HasPrefix(name, followupPrefix) {
			continue
		}
		prior, _ := v.(map[string]any)
		at, err := time.Parse(time.RFC3339Nano, coordinationString(prior, "updated_at"))
		if prior["status"] == "pending" || (err == nil && now.Before(at.Add(followupGrace))) {
			return
		}
	}
	nodes, _ := main["tasks"].([]any)
	for _, item := range nodes {
		n, _ := item.(map[string]any)
		review := coordinationString(n, "review_id")
		delivery := followupPrefix + review
		childID := coordinationString(n, "task_id")
		if !isSafeTaskID(childID) {
			continue
		}
		var evidence, submission string
		var reports []string
		var child map[string]any
		var err error
		var reviewStep, receipt, reviewSub string
		if candidate != nil {
			if candidate["task_id"] != childID {
				continue
			}
			reviewStep, receipt, reviewSub = childID, coordinationString(coordinationMap(coordinationMap(candidate, "task_notifications"), "submitted"), "event_id"), coordinationString(candidate, "submission_id")
			delivery = reviewFollowupID(main, childID, reviewSub, receipt)
			if delivery == "" {
				continue
			}
		} else if step != "" {
			if step != childID || n["status"] != "planned" {
				continue
			}
			delivery = admissionID(main, n)
		} else if n["decision_class"] == "r1" && (n["status"] == "in_progress" || n["status"] == "submitted") {
			child, err = h.coordination.read(ctx, path.Join(path.Dir(path.Dir(key)), childID, "meta.json"))
			if err != nil || child["task_id"] != childID {
				continue
			}
			evidence, submission = childID, coordinationString(child, "submission_id")
			delivery = evidenceID(main, evidence, submission)
			if delivery == "" {
				continue
			}
		} else if n["status"] != "blocked" || review == "" {
			continue
		}
		var retry *coordinationDelivery
		if notices[delivery] != nil {
			retry = h.undeliveredFollowup(ctx, main, delivery)
			if retry == nil {
				continue
			}
		}
		if candidate != nil {
			child = candidate
		} else if evidence != "" {
			reports = h.newerEvidence(ctx, key, main, child)
			if len(reports) == 0 {
				continue
			}
		} else {
			child, err = h.coordination.read(ctx, path.Join(path.Dir(path.Dir(key)), childID, "meta.json"))
		}
		if err != nil || (candidate == nil && evidence == "" && step == "" && !leaderFollowupDue(main, n, child, now)) || (step != "" && !admissionPending(main, n, child, now)) {
			continue
		}
		leader, err := h.coordination.worker(ctx, coordinationString(coordinationMap(main, "task_plan"), "actor_name"))
		if err != nil || !matchesTaskWorker(leader, coordinationString(main, "assigned_to")) || !supportsInternalTaskWake(leader.Spec.DeploymentRuntime()) {
			return
		}
		team, err := h.coordination.memberTeam(ctx, leader.Name, "team_leader", coordinationString(main, "team_id"))
		if err != nil || !team.DeletionTimestamp.IsZero() || team.Spec.EffectiveTeamName(team.Name) != candidateTeam(key) {
			return
		}
		priorID := ""
		if retry != nil {
			if retry.Event.Actor != leader.Status.MatrixUserID || retry.Event.ActorName != leader.Name || retry.Event.Team != team.Name {
				continue
			}
			priorID = retry.Event.ID
		}
		notices[delivery] = taskNotificationIntent{ReviewStep: reviewStep, ReviewReceipt: receipt, ReviewSubmission: reviewSub, EvidenceResults: reports, EvidenceStep: evidence, EvidenceSubmission: submission, AdmissionStep: step, RetryOf: priorID, Event: coordinationEvent{Kind: "task_persist", MainTaskID: id, DeliveryID: delivery}, ActorRole: authpkg.RoleTeamLeader, ActorName: leader.Name, Team: team.Name, Status: "pending", UpdatedAt: now.UTC().Format(time.RFC3339Nano)}
		next, err := json.Marshal(main)
		if err != nil || len(next) > taskMetaCommitMaxBytes || strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)) != nil {
			return
		}
		result := h.flushTaskNotification(ctx, key, delivery)
		log.Printf("Leader follow-up team=%s task=%s step=%s status=%s event=%s", team.Name, id, childID, result.Status, result.EventID)
		return
	}
}

// During a rolling upgrade an older replica may retire a new private event
// before dispatch. Re-admit once only when the archive proves no delivery.
// Keep the original receipt immutable and bind the next ID to it.
func (h *TaskHandler) undeliveredFollowup(ctx context.Context, main map[string]any, delivery string) *coordinationDelivery {
	intent := coordinationMap(coordinationMap(main, "task_notifications"), delivery)
	id := coordinationString(intent, "event_id")
	if intent["status"] != "queued" || len(id) != 32 || !isSafeTaskID(id) || intent["retry_of"] != nil || !currentInspection(main, delivery) {
		return nil
	}
	raw, err := h.oss.GetObject(ctx, coordinationDone+id+".json")
	var old coordinationDelivery
	if err != nil || json.Unmarshal(raw, &old) != nil || old.Status != "ignored" || old.Transport != "matrix" ||
		old.NativeID != "" || old.NativeStart != nil || old.MatrixEventID != "" || len(old.PreviousNativeIDs) != 0 || old.Replays != 0 || !old.DeliveredAt.IsZero() {
		return nil
	}
	e := old.Event
	if e.ID != id || e.Kind != "task_persist" || e.Protocol != "task/v1" || e.DeliveryID != delivery || e.MainTaskID != main["task_id"] ||
		e.RoomID != main["room_id"] || e.Actor != e.Recipient || e.ActorName != e.RecipientName {
		return nil
	}
	return &old
}
