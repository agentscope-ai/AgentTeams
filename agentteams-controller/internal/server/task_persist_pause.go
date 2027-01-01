package server

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// Pause is a scheduling state on the main Task. Preserve the execution phase
// in meta.json so an already running child can still commit its outcome.
func persistPaused(task map[string]any) bool {
	return task["task_kind"] == "main" && !taskStatusIsTerminal(coordinationString(task, "status")) &&
		persistStopped(coordinationMap(task, "persist"), time.Now())
}

func taskPublicStatus(task map[string]any) string {
	if persistPaused(task) {
		return "paused"
	}
	return coordinationString(task, "status")
}

// Submitted and completed executions recover only their saved delivery.
func requiresActiveTask(task map[string]json.RawMessage) bool {
	var status string
	_ = json.Unmarshal(task["status"], &status)
	return status != "submitted" && status != "completed"
}

// Recovery owns the notification even if the Leader is busy or offline.
// A retry after a failed receipt write uses the same Matrix transaction.
func (h *TaskHandler) reconcilePersistWatch(ctx context.Context, key string, body []byte) {
	var task map[string]any
	if json.Unmarshal(body, &task) != nil {
		return
	}
	if !persistPaused(task) {
		h.recoverPersistLeader(ctx, key, task, body, time.Now())
		return
	}
	watch := coordinationMap(task, "persist")
	if watch["pauseEventId"] != nil || watch["generation"] == nil || h.coordination == nil {
		return
	}
	strict, ok := h.oss.(conditionalWriter)
	if !ok {
		return
	}
	if watch["state"] != "budget_reached" {
		watch["state"] = "expired"
	}
	plan := coordinationMap(task, "task_plan")
	room, leader := coordinationString(task, "room_id"), coordinationString(plan, "actor_name")
	if leader == "" || room == "" || room != plan["room_id"] {
		return
	}
	reason := fmt.Sprintf("持续模式已到截止时间 %s，请延长截止时间", coordinationString(watch, "deadline"))
	if watch["state"] == "budget_reached" {
		used, _ := nonnegativeMetric(watch, "tokensUsed")
		limit, _ := nonnegativeMetric(watch, "maxTokens")
		reason = fmt.Sprintf("已上报 %d Token，达到预算 %d Token，请提高总预算", used, limit)
	}
	steps, done := persistSteps(task), 0
	for _, step := range steps {
		if step[1] == "completed" {
			done++
		}
	}
	message := fmt.Sprintf("任务 %s 已暂停。%s后继续。已完成 %d/%d 步，进行中的步骤仍可提交结果，暂不派发新步骤。", coordinationString(task, "task_id"), reason, done, len(steps))
	txn := "persist-pause-" + coordinationString(watch, "generation")
	event, err := h.coordination.sendMatrixContent(ctx, "worker", leader, room, txn, map[string]any{"msgtype": "m.notice", "body": message}, true)
	if err != nil || event == "" {
		return
	}
	watch["pauseEventId"] = event
	next, err := json.Marshal(task)
	if err == nil && len(next) <= taskMetaCommitMaxBytes {
		_ = strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body))
	}
}
