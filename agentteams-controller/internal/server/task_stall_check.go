package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

const stallCheckKind = "execution-check"

// Queued is a transport receipt, not proof of progress. Ask for inspection
// once per active generation. Never revoke a lease or infer completion here.
// False keeps a changing or not-yet-due snapshot out of the settled cache.
func (h *ProjectHandler) checkStalledExecution(ctx context.Context, key string, body []byte, task map[string]json.RawMessage, intents map[string]taskNotificationIntent, now time.Time) bool {
	if string(task["task_kind"]) != `"execution"` || string(task["status"]) != `"in_progress"` || len(task["amend_notification"]) == 0 {
		return true
	}
	for _, k := range []string{"submission_id", "task_submission", "task_revision", "task_review", "task_cancellation", "task_handoff"} {
		if len(task[k]) > 0 {
			return true
		}
	}
	var child map[string]any
	var run taskExecution
	if json.Unmarshal(body, &child) != nil || json.Unmarshal(task["execution"], &run) != nil ||
		run.Generation == 0 || run.State != "active" || run.Verification != nil ||
		run.Interrupted != nil || intents[stallCheckKind].CheckedGeneration >= run.Generation {
		return true
	}
	session := coordinationString(child, "session_state")
	if strings.HasPrefix(session, "waiting") || session == "paused" {
		return true
	}
	assigned := intents["assigned"]
	ev := assigned.Event
	amend := coordinationString(child, "amend_notification")
	latest := intents[amend]
	if !strings.HasPrefix(amend, "amended-") || latest.Status != "queued" ||
		latest.Event.TaskID != ev.TaskID || latest.Event.DeliveryID != ev.DeliveryID ||
		assigned.Status != "queued" || ev.Kind != "task_assigned" || ev.DeliveryID == "" ||
		!isSafeTaskID(ev.MainTaskID) || !isSafeTaskID(ev.TaskID) || path.Base(path.Dir(key)) != ev.TaskID ||
		child["task_id"] != ev.TaskID || child["main_task_id"] != ev.MainTaskID {
		return true
	}
	var history []struct{ Action, TS string }
	if json.Unmarshal(task["history"], &history) != nil || len(history) == 0 {
		return true
	}
	cutoff := now.Add(-15 * time.Minute)
	quiet := func(s string) bool {
		t, err := time.Parse(time.RFC3339Nano, s)
		return err == nil && !t.IsZero() && !t.After(cutoff)
	}
	if cp := run.Checkpoint; cp != nil {
		if cp.Result != nil || cp.Delivery != "" || cp.ReplyEvent != "" || unresolvedOperation(cp) {
			return true
		}
		if !quiet(cp.SavedAt) {
			return false
		}
	}
	// Repeated Leader amendments are not Worker progress. Anchor the
	// quiet window at the start of a consecutive amendment sequence.
	last := len(history) - 1
	for last > 0 && strings.HasPrefix(history[last].Action, "amend:") && strings.HasPrefix(history[last-1].Action, "amend:") {
		last--
	}
	if !quiet(history[last].TS) || h.coordination == nil {
		return false
	}
	strict, ok := h.oss.(conditionalWriter)
	if !ok {
		return false
	}
	worker, err := h.coordination.worker(ctx, assigned.Recipient)
	if err != nil || worker == nil || (worker.Status.AgentStatus != "running" && worker.Status.AgentStatus != "") ||
		worker.Status.RunningTaskCount == nil || *worker.Status.RunningTaskCount < 1 || !quiet(worker.Status.LastActiveAt) ||
		(worker.Status.LastRunAt != "" && !quiet(worker.Status.LastRunAt)) ||
		(worker.Status.LastWakeAt != "" && !quiet(worker.Status.LastWakeAt)) {
		return false
	}
	room := coordinationString(child, "room_id")
	mainKey := path.Join(path.Dir(path.Dir(key)), ev.MainTaskID, "meta.json")
	main, plan, _, err := h.readTaskPlan(ctx, mainKey, coordinationString(child, "task_plan_id"))
	if err != nil || room == "" || plan.RoomID != room || main["task_id"] != ev.MainTaskID ||
		main["status"] != "in_progress" || main["task_cancellation"] != nil || main["task_completion"] != nil ||
		!taskReviewMembership(main, child) || coordinationMap(coordinationMap(main, "task_attempts"), ev.TaskID) != nil {
		return false
	}
	if code, _ := h.taskExecutionAdmissionFailure(ctx, mainKey, main); code != 0 {
		return false
	}
	if code, _ := h.taskExecutionAdmissionFailure(ctx, key, child); code != 0 {
		return false
	}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: plan.ActorName, Team: assigned.Team}
	event, err := h.coordination.resolve(ctx, ev, caller)
	if err != nil || event.RecipientName != worker.Name || event.RecipientName != assigned.Recipient ||
		event.Recipient != worker.Status.MatrixUserID || event.Actor != main["assigned_to"] ||
		event.Actor == event.Recipient || event.Protocol != "task/v1" || event.RoomID != room {
		return false
	}
	current, err := h.oss.GetObject(ctx, key)
	if err != nil || !bytes.Equal(current, body) {
		return false
	}
	content := map[string]any{
		"msgtype": "m.text", "m.mentions": map[string]any{"user_ids": []string{event.Actor}},
		"body": fmt.Sprintf("%s 系统核对请求：执行节点 %s 第 %d 代已排队补充通知，至少 15 分钟未观察到新的成员活动或检查点。请核对当前代次、工具进程、审批和副作用，勿重复催办或仅凭静默重试。正常运行则等待。确有阻塞时先解除依赖，确认旧执行已结束且可安全重试后，仅对该节点使用 agt task retry-execution。需要重启时请有权限的管理员处理并确认结果。", event.Actor, event.TaskID, run.Generation),
	}
	txn := fmt.Sprintf("%s-%s-%d", stallCheckKind, event.ID, run.Generation)
	id, err := h.coordination.sendMatrixContent(ctx, authpkg.RoleWorker, event.RecipientName, room, txn, content, false)
	if err != nil || id == "" {
		return false
	}
	intents[stallCheckKind] = taskNotificationIntent{CheckedGeneration: run.Generation, Event: coordinationEvent{DeliveryID: event.DeliveryID}, ActorRole: authpkg.RoleWorker, ActorName: event.RecipientName, Team: assigned.Team, Status: "queued", Recipient: event.ActorName, EventID: id}
	task["task_notifications"], _ = json.Marshal(intents)
	next, _ := json.Marshal(task)
	return strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)) == nil
}
