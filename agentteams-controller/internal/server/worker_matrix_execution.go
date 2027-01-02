package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

const maxMatrixExecutionRetries = 3
const matrixMessageFailure = "处理失败，已停止重试。"

func (h *WorkerMatrixHandler) saveMessageAttemptFailure(ctx context.Context, input *service.WorkerMatrixInput, execution *taskExecution, deviceDelivery bool) error {
	reason := "多次恢复后仍未完成这条消息"
	switch execution.FailureReason {
	case retryExhausted:
		reason = "工具调用连续失败"
	case verificationRequired:
		reason = "上次工具调用的结果尚未确认"
	}
	data := []byte(fmt.Sprintf("%s%s，后续消息可以继续处理。\n%s · event_id=%.255q", matrixMessageFailure, reason, execution.FailureReason, input.EventID))
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	key := input.ResultPrefix() + digest + ".txt"
	if err := h.deps.OSS.PutObject(ctx, key, data); err != nil {
		return err
	}
	cp := taskCheckpoint{}
	if execution.Checkpoint != nil {
		cp = *execution.Checkpoint
	}
	cp.Version++
	cp.SavedAt = time.Now().UTC().Format(time.RFC3339Nano)
	cp.Result = &taskArtifact{Key: key, SHA256: digest, Size: int64(len(data))}
	cp.Delivery = "pending"
	cp.ReplyTxn = "matrix-reply:" + canonicalNativeHash([]any{input.MemberPrefix, input.RoomID, input.EventID, cp.Version, digest})
	if deviceDelivery {
		cp.ReplyAttempt = &matrixReplyAttempt{State: "ready"}
	}
	execution.Checkpoint = &cp
	return nil
}

func canClaimSavedReply(r *http.Request, cp *taskCheckpoint) bool {
	return cp == nil || cp.Delivery != "pending" || cp.ReplyAttempt == nil || r.Header.Get("X-AgentTeams-Reply-Scope") == "device-v1"
}

func savedReplyUpdateOnly(old, next *taskCheckpoint) bool {
	if next == nil {
		return false
	}
	a, b := *old, *next
	switch next.Delivery {
	case "pending":
		if old.ReplyAttempt == nil || old.ReplyAttempt.State != "ready" || !boundReplyDevice(next.ReplyAttempt) || next.ReplyEvent != old.ReplyEvent {
			return false
		}
		b.ReplyAttempt = a.ReplyAttempt
	case "delivered":
		// Legacy pending results can be acknowledged after positive Matrix
		// event verification. A new pending result first binds a device.
		if old.ReplyAttempt != nil && !boundReplyDevice(old.ReplyAttempt) {
			return false
		}
	default:
		return false
	}
	b.Version, b.SavedAt, b.Delivery, b.ReplyEvent = a.Version, a.SavedAt, a.Delivery, a.ReplyEvent
	x, err := json.Marshal(a)
	y, otherErr := json.Marshal(b)
	return err == nil && otherErr == nil && bytes.Equal(x, y)
}

func matrixRecoveryMode(execution taskExecution) string {
	if (execution.State == "cancelled" || execution.State == "completed" || execution.State == "failed") || (execution.Checkpoint != nil && execution.Checkpoint.Delivery == "delivered") {
		return "done"
	}
	if unresolvedOperation(execution.Checkpoint) {
		return "verify"
	}
	if execution.Checkpoint != nil && execution.Checkpoint.Delivery == "pending" {
		return "deliver"
	}
	return "resume"
}

func matrixRoomRecoveryMode(state *service.WorkerMatrixState, input *service.WorkerMatrixInput, execution taskExecution) string {
	mode := matrixRecoveryMode(execution)
	if mode != "resume" || !state.Rooms[input.RoomID].BlocksDispatch() {
		return mode
	}
	// A later sync gap gates new admissions. The process already admitted
	// for this execution keeps its claim until it releases or loses ownership.
	owner := service.WorkerStart{InstanceID: execution.InstanceID, Runtime: execution.Runtime, ProcessID: execution.ProcessID}
	if execution.State == "active" && execution.Generation > 0 && owner == state.ActiveStart {
		return mode
	}
	return "backfill"
}

func (h *WorkerMatrixHandler) GetExecution(w http.ResponseWriter, r *http.Request) {
	name, instance, runtime, account, ok := h.identity(w, r)
	if !ok {
		return
	}
	input, etag, err := h.store.InputSnapshot(r.Context(), name, r.PathValue("key"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	var execution taskExecution
	if len(input.Execution) != 0 && json.Unmarshal(input.Execution, &execution) != nil {
		writeError(w, 503, "message execution unavailable")
		return
	}
	state, _, err := h.store.Load(r.Context(), name)
	if err != nil {
		h.writeError(w, err)
		return
	}
	mode, err := h.messageRecoveryMode(r.Context(), account, state, input, execution)
	if err != nil {
		writeError(w, 503, "Task context authority unavailable")
		return
	}
	w.Header().Set("ETag", etag)
	httputil.WriteJSON(w, 200, map[string]any{"input": input, "execution": execution, "etag": etag, "instance_id": instance, "runtime": runtime, "recovery": mode})
}

func (h *WorkerMatrixHandler) UpdateExecution(w http.ResponseWriter, r *http.Request) {
	name, instance, runtime, account, ok := h.identity(w, r)
	if !ok {
		return
	}
	var request struct {
		Action     string          `json:"action"`
		InstanceID string          `json:"instance_id"`
		ProcessID  string          `json:"process_id"`
		Generation uint64          `json:"generation"`
		Checkpoint *taskCheckpoint `json:"checkpoint"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, taskMetaCommitMaxBytes))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF || request.ProcessID == "" || len(request.ProcessID) > 256 || request.ProcessID != r.Header.Get("X-AgentTeams-Process-ID") {
		writeError(w, 400, "current process identity and valid execution request required")
		return
	}
	if request.InstanceID != instance {
		writeError(w, 409, "Worker instance changed")
		return
	}
	start := service.WorkerStart{InstanceID: instance, ProcessID: request.ProcessID, Runtime: runtime}
	state, _, err := h.store.Load(r.Context(), name)
	if err != nil {
		h.writeError(w, err)
		return
	}
	if state.ActiveStart != start {
		writeError(w, 409, "register the current Worker start before executing messages")
		return
	}
	expected := strings.Trim(r.Header.Get("If-Match"), `"`)
	if expected == "" {
		writeError(w, 428, "read the message execution ETag first")
		return
	}
	input, etag, err := h.store.InputSnapshot(r.Context(), name, r.PathValue("key"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	if expected != etag {
		writeError(w, 409, "message execution changed")
		return
	}
	if input.Intent != "message" || (input.Work != nil && input.Work.Kind != "message") {
		writeError(w, 409, "Task and control inputs retain their own authoritative execution path")
		return
	}
	var execution taskExecution
	if len(input.Execution) != 0 && json.Unmarshal(input.Execution, &execution) != nil {
		writeError(w, 503, "message execution unavailable")
		return
	}
	sameProcess := execution.InstanceID == instance && execution.ProcessID == request.ProcessID
	if matrixRecoveryMode(execution) == "done" {
		if request.Action != "claim" {
			writeError(w, 409, "message execution is terminal")
			return
		}
		_ = h.retirePending(r.Context(), name, start, r.PathValue("key"))
		httputil.WriteJSON(w, 200, map[string]any{"input": input, "execution": execution, "etag": etag, "recovery": "done"})
		return
	}
	op, err := executionHandoff(r.Context(), h.deps.OSS, name, start)
	if err != nil {
		writeHandoffAdmissionError(w, err)
		return
	}
	if err := checkHandoffExecution(op, start, request.Action); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	if request.Action == "claim" && !canClaimSavedReply(r, execution.Checkpoint) {
		writeError(w, 409, "this saved result requires device-scoped Matrix delivery")
		return
	}
	var denied string
	var stopReason string
	switch request.Action {
	case "recovery_failed":
		// Count actual dispatch errors only. Polls, unavailable history and
		// unknown tool outcomes must not spend the recovery budget.
		mode := matrixRoomRecoveryMode(state, input, execution)
		if (mode != "resume" && mode != "deliver") || request.Generation != execution.Generation || request.Checkpoint != nil {
			writeError(w, 409, "message recovery changed or requires verification")
			return
		}
		execution.RecoveryFailures++
		if execution.RecoveryFailures > maxMatrixExecutionRetries {
			execution.State = "failed"
			stopReason = "DISPATCH_FAILED"
		}
	case "claim":
		mode, err := h.messageRecoveryMode(r.Context(), account, state, input, execution)
		if err != nil {
			writeError(w, 503, "Task context authority unavailable")
			return
		}
		if mode == "backfill" {
			writeError(w, 409, "backfill or verify the room's missing history before new inference")
			return
		}
		// Older adapters could persist a native input and then execute tools
		// without a shared execution record. Adoption cannot infer that the
		// persisted user row was the last action performed.
		if execution.Generation == 0 && input.NativeCommit != nil {
			execution.Checkpoint = &taskCheckpoint{Version: 1, SavedAt: time.Now().UTC().Format(time.RFC3339Nano), Operation: &taskOperation{
				ID: "legacy-native:" + r.PathValue("key"), State: "unknown", Evidence: input.NativeCommit.NativeDigest,
			}}
		}
		if !sameProcess {
			if execution.InstanceID == instance {
				writeError(w, 409, "another process owns this message execution")
				return
			}
			execution.HandoffID = ""
			execution.Generation++
			execution.InstanceID, execution.ProcessID, execution.Runtime = instance, request.ProcessID, runtime
		}
		execution.State = "active"
		if unresolvedOperation(execution.Checkpoint) {
			execution.State = "needs_verification"
		} else if mode == "resume" {
			// Deliveries and effect verification never spend inference attempts.
			// The shared CAS below fences the budget across processes and Harnesses.
			if execution.MessageAttempts < 1+maxMatrixExecutionRetries {
				execution.MessageAttempts++
			} else {
				stopReason = "MESSAGE_REPLAY"
			}
		}
	case "checkpoint", "release", "cancel", "complete":
		if !sameProcess || execution.Generation == 0 || request.Generation != execution.Generation || execution.State == "released" {
			writeError(w, 409, "message execution ownership changed")
			return
		}
		if request.Action == "complete" {
			cp := execution.Checkpoint
			if cp == nil || cp.Result == nil || len(cp.RemainingSteps) != 0 || unresolvedOperation(cp) || cp.Delivery != "pending" || (cp.ReplyAttempt == nil || cp.ReplyAttempt.State != "ready") {
				writeError(w, 409, "quiet completion requires a saved result with no outstanding operation or attempted reply")
				return
			}
			execution.State = "completed"
			break
		}
		if request.Action == "cancel" {
			execution.State = "cancelled"
			break
		}
		if matrixRecoveryMode(execution) == "deliver" && (request.Action != "checkpoint" || !savedReplyUpdateOnly(execution.Checkpoint, request.Checkpoint)) {
			writeError(w, 409, "a saved message result permits only delivery acknowledgement or cancellation")
			return
		}
		key := input.MemberPrefix + "/runtime/matrix/events/" + r.PathValue("key") + ".json"
		resultRoot := input.MemberPrefix + "/runtime/matrix/results/"
		// Old Harnesses can finish with existing flat artifacts. Nested
		// artifacts must belong to this event because retirement deletes them.
		if cp := request.Checkpoint; cp != nil {
			artifacts := append([]taskArtifact{}, cp.Artifacts...)
			if cp.Result != nil {
				artifacts = append(artifacts, *cp.Result)
			}
			for _, artifact := range artifacts {
				if strings.Contains(strings.TrimPrefix(artifact.Key, resultRoot), "/") && !strings.HasPrefix(artifact.Key, input.ResultPrefix()) {
					writeError(w, 409, "nested message artifacts must belong to this Matrix event")
					return
				}
			}
		}
		// Matrix attachments and tool returns share a namespace. Recheck
		// every attachment when staging or delivering a reply. Only ordinary
		// tool progress may reuse an exact receipt from this event.
		receiptPrefix := ""
		if request.Checkpoint != nil && request.Checkpoint.Result == nil &&
			(execution.Checkpoint == nil || execution.Checkpoint.Result == nil) {
			receiptPrefix = input.ResultPrefix()
		}
		if err := validateWorkCheckpoint(r.Context(), h.deps.OSS, key, resultRoot, receiptPrefix, execution.Checkpoint, request.Checkpoint); err != nil {
			writeError(w, 409, err.Error())
			return
		}
		warn, stop := execution.guardTool(request.Checkpoint)
		if warn {
			denied = toolWarning
			break
		}
		if next := request.Checkpoint.Operation; !stop && next != nil && next.State == "started" && strings.HasPrefix(next.ID, "tools:") {
			repeats, err := h.recovery.repeatsPendingRoomTool(r.Context(), input.RoomID, request.Checkpoint)
			if err != nil {
				writeError(w, 503, "Task context authority unavailable")
				return
			}
			if repeats {
				// Count refused proposals on this message only. The separate
				// Task operation remains untouched and still needs verification.
				if execution.Guard == nil {
					execution.Guard = &executionGuard{}
				}
				execution.Guard.PendingDenials++
				stop = execution.Guard.PendingDenials >= failureLimit
				if !stop {
					denied = "verify the previous Task tool result before repeating the same input"
					break
				}
			}
		}
		if stop {
			stopReason = retryExhausted
			if execution.Guard.PendingDenials >= failureLimit {
				stopReason = verificationRequired
			}
			denied = "Tool retry budget exhausted. Reload this message before continuing."
			break
		}
		execution.Checkpoint = request.Checkpoint
		execution.State = "active"
		if unresolvedOperation(execution.Checkpoint) {
			execution.State = "needs_verification"
		}
		if request.Action == "release" {
			if unresolvedOperation(execution.Checkpoint) {
				writeError(w, 409, "cannot release an unverified operation")
				return
			}
			execution.State = "released"
		}
	default:
		writeError(w, 400, "unsupported message execution action")
		return
	}
	if stopReason != "" {
		execution.FailureReason = stopReason
	}
	if stopReason != "" && execution.State != "failed" {
		if input.Work != nil && input.Work.LeaderIntake {
			// Triage has not established that this Human message expects a reply.
			execution.State = "completed"
		} else if err := h.saveMessageAttemptFailure(r.Context(), input, &execution, r.Header.Get("X-AgentTeams-Reply-Scope") == "device-v1"); err != nil {
			writeError(w, 503, "unable to save the message failure reply")
			return
		}
	}
	recoveryMode, err := h.messageRecoveryMode(r.Context(), account, state, input, execution)
	if err != nil {
		writeError(w, 503, "Task context authority unavailable")
		return
	}
	var savedResult string
	if request.Action != "recovery_failed" && matrixRecoveryMode(execution) == "deliver" {
		artifact := execution.Checkpoint.Result
		if artifact == nil {
			writeError(w, 409, "saved message result reference unavailable; verification required")
			return
		}
		data, err := h.deps.OSS.GetObject(r.Context(), artifact.Key)
		digest := sha256.Sum256(data)
		if err != nil || int64(len(data)) != artifact.Size || hex.EncodeToString(digest[:]) != artifact.SHA256 {
			writeError(w, 409, "saved message result unavailable or changed; verification required")
			return
		}
		savedResult = string(data)
	}
	input.Execution, _ = json.Marshal(execution)
	body, err := json.Marshal(input)
	if err != nil {
		writeError(w, 503, "message execution encoding failed")
		return
	}
	strict, ok := h.deps.OSS.(conditionalWriter)
	if !ok {
		writeError(w, 503, "strict conditional storage required")
		return
	}
	key := input.MemberPrefix + "/runtime/matrix/events/" + r.PathValue("key") + ".json"
	if err := strict.PutObjectIfMatchStrict(r.Context(), key, body, etag); err != nil {
		if errors.Is(err, oss.ErrPreconditionFailed) {
			writeError(w, 409, "message execution changed")
		} else {
			writeError(w, 503, "message execution commit failed")
		}
		return
	}
	if stopReason != "" {
		execution.recordRecovery("stop_message", stopReason)
	}
	if request.Action == "claim" && !handoffClaimStillOpen(w, r, h.deps.OSS, name, start) {
		return
	}
	if matrixRecoveryMode(execution) == "done" {
		_ = h.retirePending(r.Context(), name, start, r.PathValue("key"))
	}
	if denied != "" {
		writeError(w, 409, denied)
		return
	}
	w.Header().Set("ETag", contentETag(body))
	httputil.WriteJSON(w, 200, map[string]any{"input": input, "execution": execution, "etag": contentETag(body), "recovery": recoveryMode, "saved_result": savedResult})
}
