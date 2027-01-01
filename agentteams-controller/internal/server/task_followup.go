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
const followupPrefix = "followup-"
const followupGrace = 5 * time.Minute

func ordinaryFollowup(main map[string]any) bool {
	plan := coordinationMap(main, "task_plan")
	decision := coordinationString(main, "decision_status")
	return main["task_kind"] == "main" && (main["status"] == "in_progress" || main["status"] == "assigned") && main["persist"] == nil &&
		inputResumeAllowed(main) && (decision == "" || decision == "open") &&
		coordinationString(plan, "id") != "" && coordinationString(plan, "actor_name") != "" &&
		coordinationString(main, "room_id") != "" && main["room_id"] == plan["room_id"]
}

func currentInspection(main map[string]any, delivery string) bool {
	if !strings.HasPrefix(delivery, followupPrefix) {
		return persistRunnable(main) && coordinationMap(main, "persist")["delivery"] == delivery
	}
	if !ordinaryFollowup(main) {
		return false
	}
	intent := coordinationMap(coordinationMap(main, "task_notifications"), delivery)
	if coordinationMap(intent, "event")["delivery_id"] != delivery || (intent["status"] != "pending" && intent["status"] != "queued") {
		return false
	}
	nodes, _ := main["tasks"].([]any)
	for _, item := range nodes {
		n, _ := item.(map[string]any)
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
	strict, ok := h.oss.(conditionalWriter)
	if !ok || h.coordination == nil {
		return
	}
	var main map[string]any
	if json.Unmarshal(body, &main) != nil || !ordinaryFollowup(main) {
		return
	}
	id := coordinationString(main, "task_id")
	if !isSafeTaskID(id) || key != "teams/"+candidateTeam(key)+"/shared/tasks/"+id+"/meta.json" {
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
		if n["status"] != "blocked" || review == "" || notices[delivery] != nil || !isSafeTaskID(childID) {
			continue
		}
		child, err := h.coordination.read(ctx, path.Join(path.Dir(path.Dir(key)), childID, "meta.json"))
		if err != nil || !leaderFollowupDue(main, n, child, now) {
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
		notices[delivery] = taskNotificationIntent{Event: coordinationEvent{Kind: "task_persist", MainTaskID: id, DeliveryID: delivery}, ActorRole: authpkg.RoleTeamLeader, ActorName: leader.Name, Team: team.Name, Status: "pending", UpdatedAt: now.UTC().Format(time.RFC3339Nano)}
		next, err := json.Marshal(main)
		if err != nil || len(next) > taskMetaCommitMaxBytes || strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)) != nil {
			return
		}
		result := h.flushTaskNotification(ctx, key, delivery)
		log.Printf("Leader follow-up team=%s task=%s step=%s status=%s event=%s", team.Name, id, childID, result.Status, result.EventID)
		return
	}
}
