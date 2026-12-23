package server

import (
	"context"
	"encoding/json"
	"path"
	"strconv"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// Only a completed reply for a currently open execution can need follow-up.
func pendingTaskReply(key string, task map[string]json.RawMessage, intents map[string]taskNotificationIntent) (*taskExecution, time.Time) {
	if string(task["status"]) != `"in_progress"` || string(task["task_kind"]) != `"execution"` ||
		len(task["task_plan_id"]) == 0 || len(task["submission_id"]) > 0 || len(task["task_cancellation"]) > 0 {
		return nil, time.Time{}
	}
	assigned := intents["assigned"]
	if assigned.Status != "queued" || assigned.Event.DeliveryID == "" || assigned.Event.Kind != "task_assigned" ||
		!isSafeTaskID(assigned.Event.MainTaskID) || !isSafeTaskID(assigned.Event.TaskID) || path.Base(path.Dir(key)) != assigned.Event.TaskID {
		return nil, time.Time{}
	}
	const kind = "submission-check"
	var run taskExecution
	if json.Unmarshal(task["execution"], &run) != nil || run.State != "active" || run.Generation == 0 || run.ReplyGeneration != run.Generation {
		return nil, time.Time{}
	}
	cp := run.Checkpoint
	if cp == nil || cp.Result == nil || cp.Delivery != "delivered" || !strings.HasPrefix(cp.ReplyEvent, "$") || len(cp.RemainingSteps) > 0 || unresolvedOperation(cp) {
		return nil, time.Time{}
	}
	// Recovered executions keep the assignment ID. A replay of the same
	// delivered reply must not send another check, even across a restart.
	var reviewed, amendment, session string
	_ = json.Unmarshal(task["leader_checked_reply"], &reviewed)
	_ = json.Unmarshal(task["amend_notification"], &amendment)
	_ = json.Unmarshal(task["session_state"], &session)
	if strings.HasPrefix(session, "waiting") || session == "paused" {
		return nil, time.Time{}
	}
	revised := reviewed == cp.ReplyEvent && amendment != ""
	prior := intents[kind]
	if !revised && prior.Event.DeliveryID == assigned.Event.DeliveryID &&
		(prior.CheckedGeneration >= run.Generation || prior.CheckedReply == cp.ReplyEvent ||
			(prior.CheckedGeneration == 0 && run.Generation == 1)) {
		return nil, time.Time{}
	}
	saved, err := time.Parse(time.RFC3339Nano, cp.SavedAt)
	if err != nil {
		return nil, time.Time{}
	}

	if reviewed == cp.ReplyEvent && !revised {
		return nil, time.Time{}
	}
	return &run, saved
}

// Only a persisted final delivery can trigger review. A quiet tool call,
// elapsed task time or a chat message alone says nothing about completion.
// Return false while the notification scan must revisit this version.
func (h *ProjectHandler) checkTaskSubmission(ctx context.Context, key string, body []byte, version string, task map[string]json.RawMessage, intents map[string]taskNotificationIntent) bool {
	return h.checkPendingSubmission(ctx, key, body, version, task, intents, nil)
}

// A Leader can request the same idempotent notification before the delayed
// fallback. It cannot choose the sender, recipient, room or message.
func (h *ProjectHandler) checkPendingSubmission(ctx context.Context, key string, body []byte, version string, task map[string]json.RawMessage, intents map[string]taskNotificationIntent, expected *leaderTaskCheck) bool {
	age := 2 * time.Minute
	if expected != nil {
		age = 20 * time.Second
	}
	run, saved := pendingTaskReply(key, task, intents)
	if run == nil {
		return true
	}
	cp := run.Checkpoint
	assigned := intents["assigned"]
	const kind = "submission-check"
	if time.Since(saved) < age || h.coordination == nil {
		return false
	}
	if h.taskState == nil {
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
	if coordinationMap(coordinationMap(main, "task_attempts"), assigned.Event.TaskID) != nil {
		return true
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
	previous := cp.ReplyEvent
	if !h.reviewEvidence(ctx, task, intents, run, room, plan.ActorName, age) {
		return false
	}
	if expected != nil && cp.ReplyEvent != expected.Reply {
		return false
	}
	// Freshness is a version check against the caller's ReadTask: any
	// concurrent commit moves the token and the scan revisits this version.
	if _, fresh, err := h.taskState.ReadTask(ctx, key); err != nil || fresh != version {
		return false
	}
	content := map[string]any{
		"msgtype":      "m.text",
		"body":         event.Actor + " 系统核对请求：执行节点 " + event.TaskID + " 的负责人 " + event.Recipient + " 的本轮最终回复已送达，尚无提交回执。请用运行时已注册的 task 工具（action=get）核对原节点，勿用 read_mcp_resource。in_progress 仅表示节点未关闭，不能据此推断仍在推理。按原节点的目标、依赖和验收要求核对实际进展。若成员仅承诺稍后执行或输入存在问题，请核实阻塞原因，必要时修订原节点。若成果已就绪仅缺提交，请以 " + event.Recipient + " 开头提醒一次。若工具运行中、确实等待人工输入或审批、已提交或本轮已提醒，请勿催促。禁止代交或重派。",
		"m.mentions":   map[string]any{"user_ids": []string{event.Actor}},
		"m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": cp.ReplyEvent}},
	}
	txn := kind + "-" + event.ID + "-" + strconv.FormatUint(run.Generation, 10)
	if previous != cp.ReplyEvent {
		txn += "-" + cp.ReplyEvent
	}
	id, err := h.coordination.sendMatrixContent(ctx, authpkg.RoleWorker, event.RecipientName, room, txn, content, false)
	if err != nil || id == "" {
		return false
	}
	intents[kind] = taskNotificationIntent{CheckedGeneration: run.Generation, CheckedReply: cp.ReplyEvent, Event: coordinationEvent{DeliveryID: event.DeliveryID}, ActorRole: authpkg.RoleWorker, ActorName: event.RecipientName, Team: assigned.Team, Status: "queued", Recipient: event.ActorName, EventID: id}
	task["task_notifications"], _ = json.Marshal(intents)
	next, _ := json.Marshal(task)
	if _, commitErr := h.taskState.CommitTaskMeta(ctx, key, next, version); commitErr != nil {
		return false
	}
	return true
}
