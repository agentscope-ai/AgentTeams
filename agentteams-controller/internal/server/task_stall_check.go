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
const executionQuietWindow = 10 * time.Minute

// Inspect quiet executions independently of reminders. Ask for inspection
// once per quiet interval. Never revoke a lease or infer completion here.
// False keeps a changing or not-yet-due snapshot out of the settled cache.
func (h *TaskHandler) checkStalledExecution(ctx context.Context, key string, body []byte, task map[string]json.RawMessage, intents map[string]taskNotificationIntent, now time.Time) bool {
	preparing := string(task["status"]) == `"assigned"`
	if string(task["task_kind"]) != `"execution"` || (!preparing && string(task["status"]) != `"in_progress"`) {
		return true
	}
	for _, k := range []string{"submission_id", "task_submission", "task_revision", "task_review", "task_cancellation", "task_handoff"} {
		if len(task[k]) > 0 {
			return true
		}
	}
	var child map[string]any
	var run taskExecution
	unclaimed := preparing && len(task["execution"]) == 0
	if json.Unmarshal(body, &child) != nil {
		return true
	}
	if !unclaimed && (json.Unmarshal(task["execution"], &run) != nil ||
		run.Generation == 0 || (run.State != "active" && run.State != "needs_verification") || run.Verification != nil ||
		(preparing && run.ClaimedAt == "")) {
		return true
	}
	if prior := intents[stallCheckKind]; !unclaimed && prior.CheckedGeneration >= run.Generation {
		checked, err := time.Parse(time.RFC3339Nano, prior.UpdatedAt)
		at, parseErr := time.Parse(time.RFC3339Nano, run.progressAt())
		if prior.CheckedGeneration > run.Generation || err != nil || parseErr != nil || !at.After(checked) {
			return true
		}
	}
	session := coordinationString(child, "session_state")
	if strings.HasPrefix(session, "waiting") || session == "paused" {
		return true
	}
	assigned := intents["assigned"]
	ev := assigned.Event
	if assigned.Status != "queued" || ev.Kind != "task_assigned" || ev.DeliveryID == "" ||
		!isSafeTaskID(ev.MainTaskID) || !isSafeTaskID(ev.TaskID) || path.Base(path.Dir(key)) != ev.TaskID ||
		child["task_id"] != ev.TaskID || child["main_task_id"] != ev.MainTaskID {
		return true
	}
	var history []struct{ Action, TS string }
	if json.Unmarshal(task["history"], &history) != nil || len(history) == 0 {
		return true
	}
	cutoff := now.Add(-executionQuietWindow)
	quiet := func(s string) bool {
		return progressDue(s, now, executionQuietWindow)
	}
	room := coordinationString(child, "room_id")
	runID := fmt.Sprintf("task:%s:%s:%d", assigned.Team, ev.TaskID, run.Generation)
	var hint string
	if !unclaimed && h.runFailures != nil {
		if v, ok := h.runFailures.Get(runFailureKey{room, runID}); ok {
			if signal, ok := v.(runFailureHint); ok && now.Before(signal.expires) {
				hint = signal.event
			}
		}
	}
	if unclaimed {
		if intents[stallCheckKind].Event.DeliveryID == ev.DeliveryID {
			return true
		}
		// Older queued notifications have only the assignment history timestamp.
		if assigned.UpdatedAt != "" && !quiet(assigned.UpdatedAt) {
			return false
		}
	}
	if cp := run.Checkpoint; cp != nil {
		if cp.Result != nil || cp.Delivery != "" || cp.ReplyEvent != "" || (unresolvedOperation(cp) && run.State != "needs_verification") {
			return true
		}
		if hint == "" && !quiet(run.progressAt()) {
			return false
		}
	}
	// Repeated Leader amendments are not Worker progress. Anchor the
	// quiet window at the start of a consecutive amendment sequence.
	last := len(history) - 1
	for last > 0 && strings.HasPrefix(history[last].Action, "amend:") && strings.HasPrefix(history[last-1].Action, "amend:") {
		last--
	}
	if h.coordination == nil || (hint == "" && (!quiet(history[last].TS) || (run.ClaimedAt != "" && !quiet(run.ClaimedAt)))) {
		return false
	}
	strict, ok := h.oss.(conditionalWriter)
	if !ok {
		return false
	}
	worker, err := h.coordination.worker(ctx, assigned.Recipient)
	// Per-execution evidence takes priority over unrelated worker heartbeats.
	if err != nil || worker == nil || (hint == "" && !unclaimed && run.Checkpoint == nil && run.ClaimedAt == "" && ((worker.Status.AgentStatus != "running" && worker.Status.AgentStatus != "") ||
		(worker.Status.RunningTaskCount != nil && *worker.Status.RunningTaskCount < 1) || (worker.Status.LastActiveAt != "" && !quiet(worker.Status.LastActiveAt)) ||
		(worker.Status.LastRunAt != "" && !quiet(worker.Status.LastRunAt)) ||
		(worker.Status.LastWakeAt != "" && !quiet(worker.Status.LastWakeAt)))) {
		return false
	}
	mainKey := path.Join(path.Dir(path.Dir(key)), ev.MainTaskID, "meta.json")
	main, plan, _, _, err := h.readTaskPlan(ctx, mainKey, coordinationString(child, "task_plan_id"))
	if err != nil || room == "" || plan.RoomID != room || main["task_id"] != ev.MainTaskID ||
		(main["status"] != "in_progress" && !(preparing && (main["status"] == "planned" || main["status"] == "assigned"))) || main["task_cancellation"] != nil || main["task_completion"] != nil ||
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
	events := h.coordination.recentTaskMessages(ctx, room, authpkg.RoleTeamLeader, plan.ActorName, event.Recipient)
	reason := "至少 10 分钟未观察到新进展。"
	evidence, active := executionEvidence(events, event.Recipient, runID, cutoff)
	if hint != "" {
		// A push is only a hint. Re-read the latest event as the Leader before
		// bypassing the quiet window. A later checkpoint supersedes the failure.
		if len(events) == 0 {
			return false
		}
		at := confirmedFailure(events, event.Recipient, runID, hint)
		if at.IsZero() || at.After(now) || !failureAfter(at, history[len(history)-1].TS, run.ClaimedAt) ||
			(run.Checkpoint != nil && !failureAfter(at, run.Checkpoint.SavedAt)) {
			h.runFailures.Remove(runFailureKey{room, runID})
			return false
		}
		reason = "执行中断。"
		evidence = "当前执行已报告失败，请检查失败记录。"
	}
	if active && hint == "" {
		evidence = "工具仍活跃，但未发现结果变化。请核对作业进度，不要中断或重派。"
	}
	current, err := h.oss.GetObject(ctx, key)
	if err != nil || !bytes.Equal(current, body) {
		return false
	}
	guidance := "确认旧执行已结束、依赖已恢复且可安全重试后，仅对该节点使用 agt task retry-execution。"
	phase := fmt.Sprintf("第 %d 代", run.Generation)
	if active && hint == "" {
		guidance = "工具活跃不能证明业务进度。只核对已有作业和产物，禁止重派或中断。"
	}
	if unclaimed {
		phase = "尚未认领，"
		guidance = "请核对分派通知和 Worker 可用性，勿重复派发。"
	} else if preparing {
		guidance = "任务已认领，尚未完成准备。请检查输入和依赖，勿重复派发。"
	} else if run.Interrupted != nil || unresolvedOperation(run.Checkpoint) {
		guidance = "工具结果尚未确认。核对已有回执，禁止重复执行。仅在 recovery.reviewToken 可用时申请阻塞验收。"
	}
	content := map[string]any{
		"msgtype": "m.text", "m.mentions": map[string]any{"user_ids": []string{event.Actor}},
		"body": fmt.Sprintf("%s 执行节点 %s %s%s%s 请核对当前代次、工具进程、审批和副作用。正常运行则等待，勿重复催办。%s", event.Actor, event.TaskID, phase, reason, evidence, guidance),
	}
	txn := fmt.Sprintf("%s-%s-%d", stallCheckKind, event.ID, run.Generation)
	if run.Checkpoint != nil {
		txn += "-" + canonicalNativeHash(run.progressAt())[:16]
	}
	id, err := h.coordination.sendMatrixContent(ctx, authpkg.RoleWorker, event.RecipientName, room, txn, content, false)
	if err != nil || id == "" {
		return false
	}
	intents[stallCheckKind] = taskNotificationIntent{UpdatedAt: now.UTC().Format(time.RFC3339Nano), ProgressEvidence: evidence, CheckedGeneration: run.Generation, Event: coordinationEvent{DeliveryID: event.DeliveryID}, ActorRole: authpkg.RoleWorker, ActorName: event.RecipientName, Team: assigned.Team, Status: "queued", Recipient: event.ActorName, EventID: id}
	task["task_notifications"], _ = json.Marshal(intents)
	next, _ := json.Marshal(task)
	if strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)) != nil {
		return false
	}
	run.recordRecovery("notify_leader", noProgress)
	return true
}

// Read only the common run envelope. Never include arbitrary commands,
// arguments, output or error strings in a system-generated Leader request.
type taskRunProgress struct {
	Version string `json:"version"`
	ID      string `json:"run_id"`
	Blocks  []struct {
		Type    string          `json:"type"`
		Tool    string          `json:"tool_name"`
		Status  string          `json:"status"`
		Result  json.RawMessage `json:"result"`
		Payload json.RawMessage `json:"payload"`
	} `json:"blocks"`
}

// Matrix returns newest first. A stale start is not proof of a live process.
// Never attribute another room participant, generation or unrelated run to it.
func executionEvidence(events []roomTurnEvent, worker, run string, cutoff time.Time) (string, bool) {
	for _, e := range events {
		p := e.Content.RunProgress
		if e.Type != "m.room.message" || e.Sender != worker || p == nil || p.ID != run || e.TS <= 0 {
			continue
		}
		at := time.UnixMilli(e.TS).UTC()
		if at.After(cutoff) {
			return "", true
		}
		prefix := "最近进度 " + at.Format(time.RFC3339) + "。"
		for i := len(p.Blocks) - 1; i >= 0; i-- {
			b := p.Blocks[i]
			if b.Type != "tool_call" {
				continue
			}
			kind := "工具"
			if b.Tool == "execute_command" {
				kind = "命令"
			}
			switch b.Status {
			case "running":
				return prefix + kind + "已启动，未见结束回执。请查进程及超时记录。", false
			case "failed":
				var result struct {
					Code string `json:"code"`
					Exit *int   `json:"exit_code"`
				}
				if json.Unmarshal(b.Result, &result) == nil {
					if b.Tool == "execute_command" && result.Exit != nil {
						switch *result.Exit {
						case 127:
							return prefix + "命令退出码 127，请检查可执行文件和 PATH。", false
						case 126:
							return prefix + "命令退出码 126，请检查执行权限和文件格式。", false
						default:
							return prefix + fmt.Sprintf("命令退出码 %d，请查工具失败记录。", *result.Exit), false
						}
					}
					switch result.Code {
					case "ECONNREFUSED":
						return prefix + "工具连接被拒绝，请从执行环境核对服务端点。", false
					case "ETIMEDOUT":
						return prefix + "工具报告超时，请核对依赖和调用期限。", false
					case "EACCES":
						return prefix + "工具报告权限不足，请核对授权。", false
					}
				}
				return prefix + kind + "失败，具体原因需查原始工具记录。", false
			case "succeeded":
				return prefix + kind + "已成功，后续步骤未确认。", false
			}
		}
		return prefix + "未见可归因的工具状态。", false
	}
	return "缺少本代工具证据，原因未确认。", false
}

// AppService pushes accelerate review without polling Matrix for every
// healthy task. Eviction or a Controller restart leaves the quiet check intact.
type runFailureKey struct{ room, run string }
type runFailureHint struct {
	event   string
	expires time.Time
}

func (p *taskRunProgress) failed() bool {
	if p == nil || p.Version != "1" || !strings.HasPrefix(p.ID, "task:") || len(p.Blocks) == 0 {
		return false
	}
	last := p.Blocks[len(p.Blocks)-1]
	var payload struct {
		Kind string `json:"kind"`
	}
	return last.Type == "error" && json.Unmarshal(last.Payload, &payload) == nil && payload.Kind == "failed"
}

func (h *TaskHandler) observeRunFailure(e matrixEvent) {
	var p taskRunProgress
	if h.runFailures != nil && e.RoomID != "" && e.EventID != "" && json.Unmarshal(e.Content.Run, &p) == nil && p.failed() {
		h.runFailures.Add(runFailureKey{e.RoomID, p.ID}, runFailureHint{e.EventID, time.Now().Add(executionQuietWindow)})
	}
}

func confirmedFailure(events []roomTurnEvent, worker, run, id string) time.Time {
	for _, e := range events {
		p := e.Content.RunProgress
		if e.Type != "m.room.message" || e.Sender != worker || p == nil || p.ID != run {
			continue
		}
		if e.ID == id && e.TS > 0 && e.Content.Progress && p.failed() {
			return time.UnixMilli(e.TS)
		}
		break
	}
	return time.Time{}
}

func failureAfter(at time.Time, timestamps ...string) bool {
	for _, stamp := range timestamps {
		if stamp == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || at.UnixMilli() < t.UnixMilli() {
			return false
		}
	}
	return true
}
