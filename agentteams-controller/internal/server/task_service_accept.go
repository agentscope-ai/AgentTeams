package server

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// ProjectServiceAccept projects a service-side execution acceptance back into
// the main Task plan. The R1 gateway forwards accept/reject straight to the
// service, so the controller has no review write path to update the stored
// node state; without this projection the accepted node stays in_progress and
// dependent nodes can never be dispatched.
func (h *ProjectHandler) ProjectServiceAccept(ctx context.Context, taskID string) error {
	if h.taskForgeReader == nil || h.taskState == nil || h.coordination == nil {
		return fmt.Errorf("task projection unavailable")
	}
	claims := taskforge.Claims{ActorType: taskforge.ActorSystem, ActorID: "controller-notify", Audience: h.taskForgeClaimsAudience, IssuedAt: time.Now().Unix()}
	raw, err := h.taskForgeReader.GetTaskMeta(taskforge.WithClaims(ctx, claims), taskID)
	if err != nil {
		return err
	}
	var view struct {
		Status       string         `json:"status"`
		SubmissionID string         `json:"submission_id"`
		TeamID       string         `json:"team_id"`
		MainTaskID   string         `json:"main_task_id"`
		Metadata     map[string]any `json:"metadata_json"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		return err
	}
	mainID := view.MainTaskID
	if mainID == "" {
		mainID = notificationString(view.Metadata, "main_task_id")
	}
	if view.Status != "completed" || mainID == "" || view.SubmissionID == "" {
		return fmt.Errorf("execution is not an accepted candidate")
	}
	team := view.TeamID
	key := path.Join("teams", team, "shared/tasks", mainID, "meta.json")
	for attempt := 0; attempt < 3; attempt++ {
		body, version, err := h.taskState.ReadTask(ctx, key)
		if err != nil {
			return err
		}
		var main map[string]any
		if json.Unmarshal(body, &main) != nil {
			return fmt.Errorf("main task snapshot unavailable")
		}
		nodes, _ := main["tasks"].([]any)
		changed := false
		for _, item := range nodes {
			node, _ := item.(map[string]any)
			if notificationString(node, "task_id") != taskID {
				continue
			}
			if notificationString(node, "status") == "completed" && notificationString(node, "submission_id") == view.SubmissionID {
				continue
			}
			node["status"] = "completed"
			node["submission_id"] = view.SubmissionID
			node["review_id"] = "service-accept:" + view.SubmissionID
			changed = true
		}
		// The legacy review path queues the main-task closure notification when the
		// last node is accepted (task_review.go projectTaskOutcome). The R1 gateway
		// has no review write path, so the projection must do the same: without the
		// ready intent the Leader is never told to complete the main Task and the
		// chain ends with an accepted plan whose main node stays in_progress.
		if coordinationReady(main) {
			notices := map[string]taskNotificationIntent{}
			encodedNotices, _ := json.Marshal(main["task_notifications"])
			_ = json.Unmarshal(encodedNotices, &notices)
			if notices == nil {
				notices = map[string]taskNotificationIntent{}
			}
			if notices["ready"].Status == "" {
				name := coordinationString(coordinationMap(main, "task_plan"), "actor_name")
				role, handoffNote := authpkg.RoleTeamLeader, ""
				for _, item := range nodes {
					node, _ := item.(map[string]any)
					if notificationString(node, "task_id") != taskID {
						continue
					}
					if handoff := taskHandoffOf(node); handoff != nil {
						role, name, handoffNote = handoff.ActorRole, handoff.ActorName, handoff.Note
					}
				}
				notices["ready"] = taskNotificationIntent{Event: coordinationEvent{Kind: "main_task_ready", MainTaskID: mainID, ProjectID: coordinationString(main, "project_id"), Handoff: handoffNote},
					ActorRole: role, ActorName: name, Team: coordinationString(main, "team_id"), Status: "pending"}
				main["task_notifications"] = notices
				changed = true
			}
		}
		if !changed {
			// Already projected by an earlier delivery; still reconcile so a
			// dependent node that missed the original dispatch gets another chance.
			_ = h.flushTaskNotification(ctx, key, "ready")
			return h.reconcileTaskPlan(ctx, key)
		}
		next, _ := json.Marshal(main)
		if _, err := h.taskState.CommitTaskMeta(ctx, key, next, version); err != nil {
			if err == ErrTaskVersionConflict {
				continue
			}
			return err
		}
		// Queue the closure notification now; the 15s recovery scan retries it if
		// this admission is lost, exactly like every other task notification intent.
		_ = h.flushTaskNotification(ctx, key, "ready")
		return h.reconcileTaskPlan(ctx, key)
	}
	return ErrTaskVersionConflict
}
