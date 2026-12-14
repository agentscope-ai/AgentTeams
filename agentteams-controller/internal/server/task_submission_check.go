package server

import (
	"bytes"
	"context"
	"encoding/json"
	"path"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// Only a persisted final delivery can trigger review. A quiet tool call,
// elapsed task time or a chat message alone says nothing about completion.
// Return false while the notification scan must revisit this version.
func (h *ProjectHandler) checkTaskSubmission(ctx context.Context, key string, body []byte, task map[string]json.RawMessage, intents map[string]taskNotificationIntent) bool {
	if string(task["status"]) != `"in_progress"` || string(task["task_kind"]) != `"execution"` ||
		len(task["task_plan_id"]) == 0 || len(task["submission_id"]) > 0 || len(task["task_cancellation"]) > 0 {
		return true
	}
	assigned := intents["assigned"]
	if assigned.Status != "queued" || assigned.Event.DeliveryID == "" || assigned.Event.Kind != "task_assigned" ||
		!isSafeTaskID(assigned.Event.MainTaskID) || !isSafeTaskID(assigned.Event.TaskID) || path.Base(path.Dir(key)) != assigned.Event.TaskID {
		return true
	}
	const kind = "submission-check"
	if intents[kind].Event.DeliveryID == assigned.Event.DeliveryID {
		return true
	}
	var run taskExecution
	if json.Unmarshal(task["execution"], &run) != nil || run.State != "active" || run.Generation == 0 || run.ReplyGeneration != run.Generation {
		return true
	}
	cp := run.Checkpoint
	if cp == nil || cp.Result == nil || cp.Delivery != "delivered" || !strings.HasPrefix(cp.ReplyEvent, "$") || len(cp.RemainingSteps) > 0 || unresolvedOperation(cp) {
		return true
	}
	saved, err := time.Parse(time.RFC3339Nano, cp.SavedAt)
	if err != nil {
		return true
	}
	if time.Since(saved) < time.Minute || h.coordination == nil {
		return false
	}
	strict, ok := h.oss.(conditionalWriter)
	if !ok {
		return false
	}

	// A dependency can be handed off by a peer. Resolve the original plan
	// owner and current assignee through the same checks as a Leader dispatch.
	mainKey := path.Join(path.Dir(path.Dir(key)), assigned.Event.MainTaskID, "meta.json")
	var planID, room string
	if json.Unmarshal(task["task_plan_id"], &planID) != nil || planID == "" || json.Unmarshal(task["room_id"], &room) != nil {
		return true
	}
	main, plan, _, _, err := h.readTaskPlan(ctx, mainKey, planID)
	if err != nil {
		return false
	}
	if main["status"] != "in_progress" || plan.RoomID != room || main["task_cancellation"] != nil {
		return true
	}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: plan.ActorName, Team: assigned.Team}
	event, err := h.coordination.resolve(ctx, assigned.Event, caller)
	if err != nil {
		return false
	}
	if event.RecipientName != assigned.Recipient || event.RoomID != room || event.Actor != main["assigned_to"] || event.Actor == event.Recipient || event.Protocol != "task/v1" {
		return true
	}
	current, err := h.oss.GetObject(ctx, key)
	if err != nil || !bytes.Equal(current, body) {
		return false
	}
	content := map[string]any{
		"msgtype":      "m.text",
		"body":         event.Actor + " 系统核对请求：执行节点 " + event.TaskID + " 的负责人 " + event.Recipient + " 的本轮最终回复已送达，尚无提交回执。请用 task get 核对原节点。in_progress 仅表示节点未关闭，不能据此推断仍在推理。若原负责人未变、成果已就绪且缺少提交，请以 " + event.Recipient + " 开头提醒一次，要求复用成果、核对产物、提交该节点并确认回执。若工具仍在运行、等待输入或审批、已提交或已提醒，请勿催促。禁止代交或重派。",
		"m.mentions":   map[string]any{"user_ids": []string{event.Actor}},
		"m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": cp.ReplyEvent}},
	}
	id, err := h.coordination.sendMatrixContent(ctx, authpkg.RoleWorker, event.RecipientName, room, kind+"-"+event.ID, content, false)
	if err != nil || id == "" {
		return false
	}
	intents[kind] = taskNotificationIntent{Event: coordinationEvent{DeliveryID: event.DeliveryID}, ActorRole: authpkg.RoleWorker, ActorName: event.RecipientName, Team: assigned.Team, Status: "queued", Recipient: event.ActorName, EventID: id}
	task["task_notifications"], _ = json.Marshal(intents)
	next, _ := json.Marshal(task)
	return strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)) == nil
}
