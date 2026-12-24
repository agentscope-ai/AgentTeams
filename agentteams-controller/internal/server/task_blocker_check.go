package server

import (
	"context"
	"encoding/json"
	"errors"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"path"
	"strings"
)

// A successful correction can leave an earlier reviewed blocker in the DAG.
// Ask the owner to judge coverage once per round. Do not claim readiness.
func reviewedBlocker(main map[string]any) string {
	if main["status"] != "in_progress" || !inputResumeAllowed(main) || coordinationString(main, "task_correction_id") == "" {
		return ""
	}
	nodes, _ := main["tasks"].([]any)
	for _, item := range nodes {
		n, _ := item.(map[string]any)
		if n["status"] == "blocked" && inputResumeAllowed(n) && coordinationString(n, "review_id") != "" && isSafeTaskID(coordinationString(n, "task_id")) {
			return coordinationString(n, "task_id")
		}
	}
	return ""
}

func recordBlockerCheck(main, child map[string]any) {
	receipt := taskHandoffOf(child)
	if receipt == nil || receipt.ActorRole != authpkg.RoleWorker || !taskResultCompleted(child) || reviewedBlocker(main) == "" {
		return
	}
	round := coordinationString(main, "task_correction_id")
	if child["continuation_id"] != round {
		return
	}
	notices := coordinationMap(main, "task_notifications")
	if notices == nil {
		notices = map[string]any{}
	}
	kind := "blocker-check-" + round
	if notices[kind] != nil {
		return
	}
	notices[kind] = taskNotificationIntent{Status: "pending", ActorName: receipt.ActorName, ActorRole: receipt.ActorRole, Team: coordinationString(main, "team_id"), Event: coordinationEvent{MainTaskID: coordinationString(main, "task_id"), TaskID: coordinationString(child, "task_id"), DeliveryID: round, SubmissionID: receipt.SubmissionID}}
	main["task_notifications"] = notices
}

func (h *ProjectHandler) sendBlockerCheck(ctx context.Context, key string, main map[string]any, intent taskNotificationIntent) (coordinationAdmission, error) {
	var out coordinationAdmission
	e := intent.Event
	plan := coordinationMap(main, "task_plan")
	room := coordinationString(main, "room_id")
	blocker := reviewedBlocker(main)
	if blocker == "" || e.DeliveryID != main["task_correction_id"] || e.MainTaskID != main["task_id"] || !isSafeTaskID(e.TaskID) || !strings.HasPrefix(room, "!") || plan["room_id"] != room || intent.Team != main["team_id"] || intent.ActorRole != authpkg.RoleWorker {
		return out, errCoordinationRejected
	}
	data, err := h.oss.GetObject(ctx, path.Join(path.Dir(path.Dir(key)), e.TaskID, "meta.json"))
	if err != nil {
		return out, err
	}
	var child map[string]any
	if json.Unmarshal(data, &child) != nil {
		return out, errors.New("invalid continuation")
	}
	receipt := taskHandoffOf(child)
	if receipt == nil || receipt.ActorName != intent.ActorName || receipt.ActorRole != intent.ActorRole || receipt.SubmissionID != e.SubmissionID || child["task_id"] != e.TaskID || child["main_task_id"] != e.MainTaskID || child["continuation_id"] != e.DeliveryID || !taskResultCompleted(child) || !taskReviewMembership(main, child) {
		return out, errCoordinationRejected
	}
	c := h.coordination
	writer, err := c.worker(ctx, intent.ActorName)
	if err != nil {
		return out, err
	}
	leader, err := c.worker(ctx, coordinationString(plan, "actor_name"))
	if err != nil {
		return out, err
	}
	if !matchesTaskWorker(writer, coordinationString(child, "assigned_to")) || !matchesTaskWorker(leader, coordinationString(main, "assigned_to")) || leader.Name == writer.Name || leader.Status.MatrixUserID == "" {
		return out, errCoordinationRejected
	}
	if _, err = c.memberTeam(ctx, writer.Name, "", intent.Team); err != nil {
		return out, err
	}
	if _, err = c.memberTeam(ctx, leader.Name, "team_leader", intent.Team); err != nil {
		return out, err
	}
	out.Recipient = leader.Status.MatrixUserID
	text := out.Recipient + " 续派结果已提交，原计划仍有阻塞。请核对主任务、阻塞原因和续派产物。若已覆盖，请关联替代结果；若步骤已不再需要，请说明原因并仅取消该步骤。仍需完成的前置工作和人工审批要保留。"
	content := map[string]any{"msgtype": "m.text", "body": text, "m.mentions": map[string]any{"user_ids": []string{out.Recipient}}}
	out.EventID, err = c.sendMatrixContent(ctx, intent.ActorRole, intent.ActorName, room, "task-blocker-check-"+e.DeliveryID, content, false)
	out.Accepted = err == nil
	return out, err
}
