package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// Keep the budget with the outstanding operation, across process and container
// changes. The checkpoint remains owned by the Worker during this window.
type taskVerification struct {
	Operation string    `json:"operation"`
	Assignee  string    `json:"assignee"`
	Actor     string    `json:"actor"`
	Role      string    `json:"role"`
	Team      string    `json:"team"`
	Replaced  bool      `json:"replaced,omitempty"`
	Attempts  int       `json:"attempts"`
	Next      time.Time `json:"next"`
	Deadline  time.Time `json:"deadline"`
}

func (e *taskExecution) admitVerification(now time.Time, caller *authpkg.CallerIdentity, assignee string) bool {
	v := e.Verification
	op := e.Checkpoint.Operation.ID
	if v == nil || v.Operation != op || v.Assignee != assignee {
		v = &taskVerification{Operation: op, Assignee: assignee, Deadline: now.Add(4 * time.Minute)}
		e.Verification = v
	}
	if now.Before(v.Next) || !now.Before(v.Deadline) || v.Attempts >= 3 {
		return false
	}
	v.Attempts++
	v.Next = now.Add(time.Duration(v.Attempts) * time.Minute)
	v.Actor, v.Role, v.Team = caller.Username, caller.Role, caller.Team
	return true
}

// Return true while a verification needs another scan, including transient
// storage failures. Never mark its object version as settled during the wait.
func (h *TaskHandler) reconcileVerification(ctx context.Context, key string, body []byte, raw map[string]json.RawMessage, now time.Time) bool {
	if string(raw["status"]) != `"in_progress"` || len(raw["task_submission"]) > 0 || len(raw["task_cancellation"]) > 0 {
		return false
	}
	var run taskExecution
	if json.Unmarshal(raw["execution"], &run) != nil || run.Verification == nil || run.State != "needs_verification" || !unresolvedOperation(run.Checkpoint) {
		return false
	}
	v := run.Verification
	var task map[string]any
	if json.Unmarshal(body, &task) != nil || task["assigned_to"] != v.Assignee || v.Operation != run.Checkpoint.Operation.ID || v.Operation == "" || v.Actor == "" || v.Deadline.IsZero() {
		return false
	}
	if now.Before(v.Deadline) {
		return true
	}
	id, team := path.Base(path.Dir(key)), candidateTeam(path.Dir(path.Dir(key))+"/")
	mainID := coordinationString(task, "main_task_id")
	if task["task_id"] != id || !isSafeTaskID(mainID) || mainID == id || task["task_kind"] == "main" || h.coordination == nil {
		return true
	}
	if code, _ := h.taskExecutionAdmissionFailure(ctx, key, task); code != 0 {
		return true
	}
	mainKey := path.Join(path.Dir(path.Dir(key)), mainID, "meta.json")
	main, err := h.coordination.read(ctx, mainKey)
	if err != nil || main["task_id"] != mainID || main["task_cancellation"] != nil || !taskReviewMembership(main, task) {
		return true
	}
	if superseded, err := h.taskExecutionSuperseded(ctx, key, raw); err != nil || superseded {
		return true
	}
	// Starting a node commits the child before its projection in the main
	// plan. A crash between those writes must not strand verification.
	if main["task_plan"] != nil {
		if code, _ := h.taskExecutionAdmissionFailure(ctx, mainKey, main); code != 0 {
			return true
		}
		if current, err := h.oss.GetObject(ctx, key); err != nil || !bytes.Equal(current, body) {
			return true
		}
		if err := h.advanceMainTaskExecution(ctx, key, body); err != nil {
			return true
		}
		main, err = h.coordination.read(ctx, mainKey)
	}
	if err != nil || main["status"] != "in_progress" || main["task_cancellation"] != nil || !taskReviewMembership(main, task) {
		return true
	}
	caller := &authpkg.CallerIdentity{Role: v.Role, Username: v.Actor, Team: v.Team}
	h.submitRecoveryBlocker(ctx, key, body, task, run, team, caller, fmt.Sprintf("Worker recovery could not confirm operation %s. Check the existing receipt, output or external state. Continue from confirmed work. Do not repeat an uncertain action. Request a human decision if required.", v.Operation))
	return true
}

// Preserve the original execution and its evidence. The submission uses the
// existing review outbox and never dispatches a replacement on its own.
func (h *TaskHandler) submitRecoveryBlocker(ctx context.Context, key string, body []byte, task map[string]any, run taskExecution, team string, caller *authpkg.CallerIdentity, summary string) bool {
	id := path.Base(path.Dir(key))
	strict, ok := h.oss.(conditionalWriter)
	create, canCreate := h.oss.(createIfAbsentWriter)
	if !ok || !canCreate {
		return false
	}
	input := taskSubmitRequest{Status: "BLOCKED", Summary: summary}
	report := []byte(input.Summary)
	hash := sha256.Sum256(report)
	reportDigest := fmt.Sprintf("%x", hash)
	blob := path.Join(path.Dir(key), "artifacts", reportDigest)
	if err := create.PutObjectIfNoneMatchStrict(ctx, blob, report); err != nil {
		if !errors.Is(err, oss.ErrPreconditionFailed) {
			return false
		}
		saved, err := h.oss.GetObject(ctx, blob)
		if err != nil || sha256.Sum256(saved) != hash {
			return false
		}
	}
	canonical, _ := json.Marshal(input)
	submission, err := recordTaskSubmission(task, team, id, run, input, fmt.Sprintf("%x", sha256.Sum256(canonical)), reportDigest, []string{}, caller, false)
	if err != nil {
		return false
	}
	submission.RecoveryIssue = executionProblem(run)
	task["task_submission"] = submission
	next, err := json.Marshal(task)
	if err == nil && len(next) <= taskMetaCommitMaxBytes && strict.PutObjectIfMatchStrict(ctx, key, next, contentETag(body)) == nil {
		if issue := submission.RecoveryIssue; issue != nil {
			run.recordRecovery("blocker_review", issue.Kind)
		}
		h.flushTaskNotification(ctx, key, "submitted")
		return true
	}
	return false
}
