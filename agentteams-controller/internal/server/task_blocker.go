package server

import (
	"encoding/json"
	"net/http"
	"path"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

func canReportBlocker(task map[string]any, run taskExecution) bool {
	session := coordinationString(task, "session_state")
	if run.Generation == 0 || session == "paused" || strings.HasPrefix(session, "waiting") ||
		task["task_kind"] != "execution" || task["task_submission"] != nil || task["task_cancellation"] != nil ||
		task["task_review"] != nil || task["task_revision"] != nil || task["task_handoff"] != nil ||
		coordinationString(task, "submission_id") != "" {
		return false
	}
	cp := run.Checkpoint
	return cp == nil || (cp.Result == nil && cp.Delivery == "" && cp.ReplyEvent == "")
}

// A started tool alone is not proof of interruption. Only a recovery claim
// or an explicitly parked operation permits escalation. Never verify by fiat.
func blockerReviewToken(task map[string]any, run taskExecution) string {
	if task["status"] != "in_progress" || !canReportBlocker(task, run) {
		return ""
	}
	v := run.Verification
	pending := run.State == "needs_verification" && unresolvedOperation(run.Checkpoint) &&
		v != nil && v.Attempts > 0 && v.Operation == run.Checkpoint.Operation.ID && v.Assignee == task["assigned_to"]
	parked := run.State == "active" && run.Interrupted != nil && !unresolvedOperation(run.Checkpoint)
	if !pending && !parked {
		return ""
	}
	return canonicalNativeHash([]any{task["task_id"], task["assigned_to"], task["spec"], run})
}

func (h *ProjectHandler) reportExecutionBlocker(w http.ResponseWriter, r *http.Request, key, team string, body []byte, task map[string]any, run taskExecution, actor, reason string, deniedTool bool) {
	ctx := r.Context()
	id, mainID := path.Base(path.Dir(key)), coordinationString(task, "main_task_id")
	planID := coordinationString(task, "task_plan_id")
	if !isSafeTaskID(mainID) || planID == "" || task["task_id"] != id || task["team_id"] != team || !canReportBlocker(task, run) {
		writeError(w, 409, "execution cannot be handed to review")
		return
	}
	mainKey := path.Join(path.Dir(path.Dir(key)), mainID, "meta.json")
	main, plan, _, _, err := h.readTaskPlan(ctx, mainKey, planID)
	if err != nil || main["task_id"] != mainID || main["team_id"] != team || main["task_cancellation"] != nil ||
		main["task_completion"] != nil || !taskReviewMembership(main, task) || plan.RoomID == "" || task["room_id"] != plan.RoomID ||
		coordinationMap(coordinationMap(main, "task_attempts"), id) != nil ||
		(main["status"] != "in_progress" && main["status"] != "assigned" && main["status"] != "planned") {
		writeError(w, 409, "execution plan changed")
		return
	}
	if !h.taskExecutionAdmission(w, r, mainKey, main) || !h.taskExecutionAdmission(w, r, key, task) {
		return
	}
	summary := "Task preparation failed before model start. Check assignment inputs and access before retrying."
	if run.Guard != nil && run.Guard.Warned {
		summary = "Repeated tool failures exhausted the retry budget. Inspect existing effects and change the method before continuing."
	}
	if run.Guard != nil && run.Guard.EmptyTurns >= failureLimit {
		summary = "Repeated turns ended without progress. Check model access, inputs and existing effects before continuing."
	}
	if run.Interrupted != nil || unresolvedOperation(run.Checkpoint) {
		summary = "Tool outcome is unknown. Verify receipts and external state before continuing. Do not replay uncertain actions."
	}
	if task["status"] == "assigned" {
		task["status"] = "in_progress"
		appendTaskOperationHistory(task, "assigned", "in_progress", "preparation_failed", actor)
	}
	projection, _ := json.Marshal(task)
	if err := h.advanceMainTaskExecution(ctx, key, projection); err != nil {
		writeError(w, 503, "cannot project blocked execution")
		return
	}
	appendTaskOperationHistory(task, "in_progress", "in_progress", "request_blocker_review", actor)
	// Route the notification from the assigned Worker. Keep the initiating
	// identity in history and in the report for the reviewer.
	sender := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: coordinationString(task, "assigned_to"), Team: team}
	if !h.submitRecoveryBlocker(ctx, key, body, task, run, team, sender, summary+" Requested by "+actor+". "+reason) {
		writeError(w, 409, "blocker report not confirmed; reread the execution")
		return
	}
	// A rejected tool or begin request must never look like admission, even
	// when the separate review notification was committed successfully.
	if deniedTool {
		writeError(w, 409, "Tool retry budget exhausted. Execution submitted for review.")
		return
	}
	httputil.WriteJSON(w, 200, map[string]any{"task": publicTaskResource(id, team, task), "reviewRequested": true})
}
