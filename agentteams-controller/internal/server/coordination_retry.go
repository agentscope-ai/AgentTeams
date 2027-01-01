package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

func (h *CoordinationHandler) completionOperationState(ctx context.Context, e coordinationEvent) (string, error) {
	key := canonicalNativeLedgerKey([]string{h.deps.Namespace, "worker", e.RecipientName, "task", e.StorageTeam, e.MainTaskID})
	data, err := h.deps.OSS.GetObject(ctx, key)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var operation canonicalNativeOperation
	if err := json.Unmarshal(data, &operation); err != nil {
		return "", err
	}
	if operation.Action == "complete" && operation.TaskID == e.MainTaskID && operation.Team == e.StorageTeam {
		return operation.State, nil
	}
	return "", nil
}

// A terminal inbox failure can precede the phase begin callback. Do not
// leave that attempt running or automatically replay a possible side effect.
func (d *coordinationDelivery) recordExhaustedPhase(e coordinationEvent, run taskExecution) bool {
	if run.State != "failed" || run.RecoveryFailures <= maxMatrixExecutionRetries {
		return false
	}
	d.Status = "failed"
	d.HandoffRetryable = false
	switch e.Kind {
	case "handoff":
		d.Error = "队长启动任务失败，已耗尽执行重试。"
		d.HandoffRetryable = len(e.Tasks) == 1 && run.Checkpoint == nil
		if !d.HandoffRetryable {
			d.Error += "请先核验已有的任务操作。"
		}
	case "task_submitted":
		d.Error = "队长验收节点失败，已耗尽执行重试。请核对提交记录。"
	case "main_task_ready":
		d.Error = "队长总体验收失败，已耗尽执行重试。请核对主任务状态。"
	}
	return true
}

// Use the exact attempt's durable execution record. Silence or elapsed time
// alone cannot end an active phase or justify a retry.
func (h *CoordinationHandler) recoverUnfinishedPhase(ctx context.Context, d *coordinationDelivery, e coordinationEvent) {
	now := time.Now().UTC()
	if e.Protocol != "task/v1" || !supportsInternalTaskWake(e.RecipientRuntime) || !strings.HasPrefix(d.MatrixEventID, "$") || d.NativeID != "matrix:"+d.MatrixEventID || slices.Contains(d.PreviousNativeIDs, d.NativeID) {
		return
	}
	if d.NativeStart == nil {
		h.recoverMissingPhase(ctx, d, e)
		return
	}
	if now.Before(d.CompletionCheckAt) {
		return
	}
	d.CompletionCheckAt = now.Add(time.Minute)
	run, ok := h.phaseExecution(ctx, d, e)
	if !ok {
		return
	}
	cp := run.Checkpoint
	if d.recordExhaustedPhase(e, run) {
		return
	}
	if run.State != "active" && run.State != "completed" {
		return
	}
	if cp == nil || cp.Delivery != "delivered" || cp.Result == nil || !strings.HasPrefix(cp.ReplyEvent, "$") || len(cp.RemainingSteps) > 0 || unresolvedOperation(cp) {
		return
	}
	saved, err := time.Parse(time.RFC3339Nano, cp.SavedAt)
	if err != nil {
		return
	}
	if due := saved.Add(time.Minute); now.Before(due) {
		d.CompletionCheckAt = due
		return
	}
	if e.Kind == "main_task_ready" {
		main, _, err := h.state(ctx, e)
		if err != nil {
			return
		}
		// A delivered reply can request a human decision. With an active
		// watch, let its private check own follow-up instead of replaying
		// the public notification. This does not accept or close the task.
		if persistRunnable(main) {
			d.Status, d.Error = "completed", ""
			return
		}
	}
	if settled, err := h.settleHumanReview(ctx, d); err != nil || settled {
		return
	}
	if pending, err := h.coordinationPhasePending(ctx, d.Event); err == nil && pending {
		d.queueNativeRetry()
	}
}

func (h *CoordinationHandler) phaseExecution(ctx context.Context, d *coordinationDelivery, e coordinationEvent) (taskExecution, bool) {
	if d.NativeStart == nil || !strings.HasPrefix(d.MatrixEventID, "$") || d.NativeID != "matrix:"+d.MatrixEventID {
		return taskExecution{}, false
	}
	worker, err := h.worker(ctx, e.RecipientName)
	if err != nil {
		return taskExecution{}, false
	}
	store := service.WorkerMatrixStore{Storage: h.deps.OSS}
	input, err := store.Input(ctx, worker.Spec.EffectiveWorkerName(worker.Name), service.WorkerMatrixEventKey(e.RoomID, d.MatrixEventID))
	if err != nil {
		return taskExecution{}, false
	}
	var run taskExecution
	if json.Unmarshal(input.Execution, &run) != nil ||
		run.InstanceID != d.NativeStart.InstanceID || run.ProcessID != d.NativeStart.ProcessID || run.Runtime != d.NativeStart.Runtime {
		return taskExecution{}, false
	}
	return run, true
}

// NO_REPLY is a saved decision to wait. Settle only this exact ready
// notification, never the watched task or an unconfirmed operation.
func (h *CoordinationHandler) waitingForWatch(ctx context.Context, d *coordinationDelivery) bool {
	e := d.Event
	if e.Kind != "main_task_ready" {
		return false
	}
	main, _, err := h.state(ctx, e)
	if err != nil || !persistRunnable(main) {
		return false
	}
	run, ok := h.phaseExecution(ctx, d, e)
	cp := run.Checkpoint
	if !ok || (run.State != "active" && run.State != "completed") || cp == nil || cp.Result == nil || cp.Delivery != "pending" || cp.ReplyEvent != "" || len(cp.RemainingSteps) > 0 || unresolvedOperation(cp) {
		return false
	}
	const silent = "NO_REPLY"
	if cp.Result.Size != int64(len(silent)) || cp.Result.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(silent))) {
		return false
	}
	op, err := h.completionOperationState(ctx, e)
	return err == nil && op != "started" && op != "unknown"
}

// retryAfterNativeFailure is called only after the framework has ended a turn
// with a retryable Task-tool error. Polling an unfinished task is not this fact.
// The caller must persist the changed delivery with its original CAS condition.
func (h *CoordinationHandler) retryAfterNativeFailure(ctx context.Context, d *coordinationDelivery, nativeID string) (bool, error) {
	if d.Event.Protocol != "task/v1" || d.Transport != "matrix" ||
		(d.Event.Kind != "handoff" && d.Event.Kind != "task_submitted" && d.Event.Kind != "main_task_ready") {
		return false, fmt.Errorf("event does not support coordination-phase recovery")
	}
	if slices.Contains(d.PreviousNativeIDs, nativeID) {
		return true, nil // A lost response must not restart a newer attempt.
	}
	if nativeID == "" || nativeID != d.NativeID {
		return false, fmt.Errorf("native delivery attempt changed")
	}
	pending, err := h.coordinationPhasePending(ctx, d.Event)
	if err != nil || !pending {
		return false, err
	}
	if settled, err := h.settleHumanReview(ctx, d); err != nil || settled {
		return false, err
	}
	if h.waitingForWatch(ctx, d) {
		d.Status, d.Error = "completed", ""
		return false, nil
	}
	return d.queueNativeRetry(), nil
}

// Only settle the notification. The pending approval remains bound to the
// submission and a human decision queues a distinct review round.
func (h *CoordinationHandler) settleHumanReview(ctx context.Context, d *coordinationDelivery) (bool, error) {
	if d.Event.Kind != "task_submitted" {
		return false, nil
	}
	_, child, err := h.state(ctx, d.Event)
	if err != nil {
		return false, err
	}
	if child["submission_id"] != d.Event.SubmissionID || humanReviewState(child) != "pending" {
		return false, nil
	}
	d.Status, d.Error = "completed", ""
	return true, nil
}

func (d *coordinationDelivery) queueNativeRetry() bool {
	if d.Replays >= maxMatrixExecutionRetries {
		d.Status = "failed"
		d.Error = "处理失败：多次尝试后仍未完成，已停止重试。"
		d.NativeStart = nil
		d.NextAttempt = time.Time{}
		return false
	}
	d.queueNextNativeAttempt()
	return true
}

func (d *coordinationDelivery) queueNextNativeAttempt() {
	d.Inbox = nil
	d.PreviousNativeIDs = append(d.PreviousNativeIDs, d.NativeID)
	d.NativeID, d.MatrixEventID, d.Error = "", "", ""
	d.NativeStart = nil
	d.Status = "queued"
	d.HandoffCheckAt = time.Time{}
	d.CompletionCheckAt = time.Time{}
	d.Replays++
	d.HandoffRetryable = false
	d.NextAttempt = time.Now().UTC().Add(2 * time.Second)
}

// Allow a cold consumer to finish its initial sync. This is a receipt
// deadline, never a deadline on a Leader's planning turn.
const handoffReceiptTimeout = 2 * time.Minute

func (h *CoordinationHandler) recoverMissingPhase(ctx context.Context, d *coordinationDelivery, e coordinationEvent) {
	if d.NativeStart != nil || !supportsInternalTaskWake(e.RecipientRuntime) {
		return
	}
	now := time.Now().UTC()
	if d.HandoffCheckAt.IsZero() {
		// Older receipts have no send timestamp. Give them a full interval.
		d.HandoffCheckAt = now.Add(handoffReceiptTimeout)
		return
	}
	if now.Before(d.HandoffCheckAt) {
		return
	}
	eventID, ok := strings.CutPrefix(d.NativeID, "matrix:")
	if !ok || !strings.HasPrefix(eventID, "$") {
		return
	}
	worker, err := h.worker(ctx, e.RecipientName)
	if err != nil {
		d.Error = "handoff recipient unavailable"
		return
	}
	store := service.WorkerMatrixStore{Storage: h.deps.OSS}
	input, err := store.Input(ctx, worker.Spec.EffectiveWorkerName(worker.Name), service.WorkerMatrixEventKey(e.RoomID, eventID))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		d.Error = "handoff inbox unavailable"
		return
	}
	d.Error = ""
	if input != nil && (input.Intent != "context" || input.Work != nil || len(input.Execution) > 0 || input.NativeCommit != nil) {
		d.HandoffCheckAt = now.Add(handoffReceiptTimeout)
		if len(input.Execution) > 0 {
			var run taskExecution
			if json.Unmarshal(input.Execution, &run) != nil {
				d.Error = "invalid inbox execution"
				return
			}
			if d.recordExhaustedPhase(e, run) {
				return
			}
			if e.Kind == "task_persist" && run.State == "completed" && !unresolvedOperation(run.Checkpoint) && run.Interrupted == nil {
				d.Status, d.Error = "completed", ""
			}
			return
		}
		if input.NativeCommit != nil || input.ContentDigest != "" {
			d.Error = "native receipt requires verification"
			return
		}
		state, _, err := store.Load(ctx, worker.Spec.EffectiveWorkerName(worker.Name))
		if err != nil {
			d.Error = "inbox queue unavailable"
			return
		}
		key := service.WorkerMatrixEventKey(e.RoomID, eventID)
		pos := slices.Index(state.Pending, key)
		// An advancing queue is live. For an idle head, allow an entire
		// quiet window before replacing the wake. Unknown occupancy stays
		// with the original consumer. Its pending record is never removed.
		d.Inbox = d.Inbox.observe(fmt.Sprintf("%s:%d", key, pos), now.Format(time.RFC3339Nano))
		if h.waitForTaskWake(ctx, e, d) {
			return
		}
		busy := worker.Status.RunningTaskCount != nil && *worker.Status.RunningTaskCount > 0
		if pos > 0 || busy || (pos == 0 && worker.Status.RunningTaskCount == nil) {
			if progressDue(d.Inbox.Since, now, executionQuietWindow) {
				d.Error = "inbox waiting for consumer verification"
			}
			return
		}
		grace := handoffReceiptTimeout
		if pos == 0 {
			grace = executionQuietWindow
		}
		if !progressDue(d.Inbox.Since, now, grace) {
			return
		}
	}
	// The outbox CAS fences a concurrent NativePhase begin on this receipt.
	if pending, err := h.coordinationPhasePending(ctx, e); err == nil && pending {
		if settled, err := h.settleHumanReview(ctx, d); err != nil || settled {
			return
		}
		d.queueNativeRetry()
	}
}

func (h *CoordinationHandler) coordinationPhasePending(ctx context.Context, event coordinationEvent) (bool, error) {
	e, err := h.resolve(ctx, event, &authpkg.CallerIdentity{
		Role: event.ActorRole, Username: event.ActorName, Team: event.Team,
	})
	if errors.Is(err, errCoordinationRejected) {
		return false, nil // Cancellation/reassignment invalidates the old work.
	}
	if err != nil {
		return false, err
	}
	if e.Recipient != event.Recipient {
		return false, nil
	}
	main, task, err := h.state(ctx, e)
	if err != nil {
		return false, err
	}
	pending := false
	switch e.Kind {
	case "task_persist":
		pending = currentInspection(main, e.DeliveryID)
	case "handoff":
		pending, err = h.handoffNeedsPlan(ctx, e)
		if err != nil {
			return false, err
		}
	case "task_submitted":
		state := coordinationString(main, "status")
		pending = state != "cancelled" && state != "completed" && state != "blocked" &&
			coordinationString(task, "status") == "submitted" && coordinationString(task, "submission_id") == e.SubmissionID
	case "main_task_ready":
		state := coordinationString(main, "status")
		pending = (state == "in_progress" || state == "submitted") && coordinationReady(main)
	}
	return pending, nil
}

func (h *CoordinationHandler) handoffNeedsPlan(ctx context.Context, e coordinationEvent) (bool, error) {
	ids, err := h.handoffPendingTaskIDs(ctx, e)
	return len(ids) > 0, err
}

func (h *CoordinationHandler) handoffPendingTaskIDs(ctx context.Context, e coordinationEvent) ([]string, error) {
	var pending []string
	for _, request := range e.Tasks {
		current, err := h.read(ctx, path.Join("teams", e.StorageTeam, "shared/tasks", request.TaskID, "meta.json"))
		if err != nil {
			return nil, err
		}
		state := coordinationString(current, "status")
		if current["task_plan"] == nil && state != "cancelled" && state != "completed" && state != "blocked" {
			pending = append(pending, request.TaskID)
		}
	}
	return pending, nil
}

func (d coordinationDelivery) matrixTransactionID() string {
	if d.Replays > 0 {
		return fmt.Sprintf("%s-retry-%d", d.Event.ID, d.Replays)
	}
	return d.Event.ID
}

func (h *CoordinationHandler) recoverChangedNativeStart(ctx context.Context, d *coordinationDelivery) (bool, error) {
	if d.NativeStart == nil || d.NativeID == "" {
		return false, nil
	}
	worker, err := h.worker(ctx, d.Event.RecipientName)
	if err != nil {
		return false, err
	}
	store := service.WorkerMatrixStore{Storage: h.deps.OSS}
	state, _, err := store.Load(ctx, worker.Spec.EffectiveWorkerName(worker.Name))
	if err != nil {
		return false, err
	}
	if state.ActiveStart.InstanceID == "" || state.ActiveStart.ProcessID == "" || state.ActiveStart == *d.NativeStart {
		return false, nil
	}
	queued, err := h.retryAfterNativeFailure(ctx, d, d.NativeID)
	return queued || d.Status == "failed" || d.Status == "completed", err
}
