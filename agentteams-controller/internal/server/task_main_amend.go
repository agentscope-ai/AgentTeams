package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

func mainTaskAmendmentID(id string, input taskAmendRequest) string {
	return canonicalNativeHash([]any{"main-task-amendment", id, input})
}

// amendMainTask adds a correction DAG in the existing task room. Work already
// accepted remains an input to the correction, and its delivery stays immutable.
func (h *TaskHandler) amendMainTask(w http.ResponseWriter, r *http.Request, key, team, id string, input taskAmendRequest, strict conditionalWriter) {
	if h.coordination == nil {
		writeError(w, 503, "task plan coordination unavailable")
		return
	}
	correctionID := mainTaskAmendmentID(id, input)
	caller := authpkg.CallerFromContext(r.Context())
	for attempt := 0; attempt < 3; attempt++ {
		body, err := h.oss.GetObject(r.Context(), key)
		var main map[string]any
		if err != nil || json.Unmarshal(body, &main) != nil || main["task_id"] != id || main["task_kind"] != "main" {
			writeError(w, 503, "main Task snapshot unavailable")
			return
		}
		if !h.ownsMainTask(w, r, main) {
			return
		}
		if rejectSupersededChange(w, main, correctionID) {
			return
		}
		amendments := coordinationMap(main, "task_plan_amendments")
		if main["task_deleting"] == true {
			writeError(w, 409, "task deletion is in progress")
			return
		}
		if amendments[correctionID] == nil {
			status := coordinationString(main, "status")
			var plan taskPlan
			if main["task_plan"] == nil && (status == "planned" || status == "cancelled") {
				leader, err := h.coordination.worker(r.Context(), caller.Username)
				if err != nil {
					writeError(w, 403, "registered Team Leader required")
					return
				}
				plan = taskPlan{ID: correctionID, ActorName: leader.Name, RoomID: coordinationString(main, "room_id"), Request: taskPlanRequest{Nodes: input.ReplacementNodes}}
				main["plan_type"], main["dispatch_mode"] = "dag", "automatic"
			} else {
				raw, _ := json.Marshal(main["task_plan"])
				if json.Unmarshal(raw, &plan) != nil || !validArtifactDigest(plan.ID) {
					writeError(w, 409, "saved task plan unavailable")
					return
				}
			}
			if !h.taskExecutionAdmission(w, r, key, main) || !h.validatePlanAssignees(w, r, input.ReplacementNodes, plan.ActorName) {
				return
			}
			if (status == "cancelled" && main["task_cancellation_applied"] != true) || main["task_cancellation_applied"] == false {
				if err := h.reconcileTaskCancellation(r.Context(), key); err != nil {
					writeError(w, 409, "previous cancellation is still being reconciled")
					return
				}
				continue
			}
			if existing := conflictingCorrectionStep(main, status, input.ReplacementNodes); existing != "" {
				writeError(w, 409, "main Task amendments only add steps; step "+existing+" is already active. No changes made. Read the current plan and amend the execution ID directly, use remove for an obsolete planned step, or use fresh IDs for genuinely new work")
				return
			}
			if !appendMainTaskCorrection(main, id, status, correctionID, input, amendments) {
				writeError(w, 400, "correction exceeds execution node limit or references an unaccepted input")
				return
			}
			if run := r.Header.Get("X-AgentTeams-Run-ID"); run != "" {
				coordinationMap(coordinationMap(main, "task_plan_amendments"), correctionID)["run_id"] = run
			}
			// Commit one public note for the whole round, independently of
			// the number of assignments. Never replay historical audit notes.
			plan.PendingAmendments = append(plan.PendingAmendments, correctionID)
			if saved := coordinationMap(main, "task_plan"); saved != nil {
				saved["pending_amendments"] = plan.PendingAmendments
			} else {
				main["task_plan"] = plan
			}
			appendTaskOperationHistory(main, status, "in_progress", "amend: "+input.Note, authzActor(caller))
			next, err := json.Marshal(main)
			if err != nil || len(next) > taskMetaCommitMaxBytes {
				writeError(w, 413, "correction exceeds main task record limit")
				return
			}
			if err := strict.PutObjectIfMatchStrict(r.Context(), key, next, contentETag(body)); errors.Is(err, oss.ErrPreconditionFailed) {
				continue
			} else if err != nil {
				writeError(w, 503, "correction commit uncertain; retry unchanged correction")
				return
			}
		}
		progress := "ready"
		if err := h.reconcileTaskPlan(r.Context(), key); err != nil {
			progress = "pending"
		}
		if current, _, _, _, err := h.readTaskPlan(r.Context(), key, ""); err == nil {
			main = current
		}
		httputil.WriteJSON(w, 200, map[string]any{"task": publicTaskResource(id, team, main), "effect": "committed", "correctionId": correctionID, "dispatchStatus": progress, "nextAction": "Your change note and assignments are handled by the task room. Do not repeat them."})
		return
	}
	writeError(w, 409, "main task changed while saving correction; retry unchanged correction")
}

// Check the same current execution IDs before reserving a native operation
// and again against the snapshot used for the conditional plan write.
func correctionInputs(main map[string]any, added []taskPlanNode) ([]string, bool) {
	nodes, _ := main["tasks"].([]any)
	var accepted []string
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		if node["status"] == "completed" {
			accepted = append(accepted, coordinationString(node, "task_id"))
		}
	}
	for _, node := range added {
		for _, source := range node.AcceptedInputIDs {
			if !slices.Contains(accepted, source) {
				return nil, false
			}
		}
	}
	return accepted, true
}

func appendMainTaskCorrection(main map[string]any, id, status, round string, input taskAmendRequest, amendments map[string]any) bool {
	oldNodes, _ := main["tasks"].([]any)
	nodes := make([]any, 0, len(oldNodes)+len(input.ReplacementNodes))
	accepted, ok := correctionInputs(main, input.ReplacementNodes)
	if !ok {
		return false
	}
	attempts := coordinationMap(main, "task_attempts")
	if attempts == nil {
		attempts = map[string]any{}
	}
	for _, item := range oldNodes {
		node, _ := item.(map[string]any)
		if node["status"] != "completed" && taskStatusIsTerminal(status) {
			// An explicit new plan can continue a terminal Task without reviving its
			// old Workers. The archived execution remains readable as evidence.
			node["rework_to"] = reworkExecutionID(round, input.ReplacementNodes[0].ID)
			attempts[coordinationString(node, "task_id")] = node
			continue
		}
		nodes = append(nodes, item)
	}
	if len(nodes)+len(input.ReplacementNodes) > 50 {
		return false
	}
	for _, node := range input.ReplacementNodes {
		dependencies := make([]string, 0, len(node.DependsOn))
		for _, dependency := range node.DependsOn {
			dependencies = append(dependencies, reworkExecutionID(round, dependency))
		}
		inputs := node.AcceptedInputIDs
		if inputs == nil && len(dependencies) == 0 {
			inputs = accepted
		}
		executionID := reworkExecutionID(round, node.ID)
		assignment := map[string]any{"task_id": executionID, "step_id": executionID, "correction_local_id": node.ID,
			"title": node.Title, "assigned_to": node.AssignedTo, "depends_on": dependencies,
			"status": "planned", "task_kind": "execution", "parent_task_id": id,
			"spec": "# Original request\n" + coordinationString(main, "spec") + "\n\n# Correction\n" + input.Spec + "\n\n# Your assignment\n" + node.Spec}
		if len(node.DependsOn) == 0 {
			assignment["continuation_id"] = round
		}
		if len(inputs) > 0 {
			assignment["accepted_input_ids"] = []string(inputs)
		}
		if node.RequireHumanApproval {
			assignment["decision_class"] = "r1"
		}
		nodes = append(nodes, assignment)
	}
	if amendments == nil {
		amendments = map[string]any{}
	}
	previous := map[string]any{"from": status, "note": input.Note}
	for _, field := range []string{"task_archived", "task_completion", "completed_at", "summary", "result_status", "result_path", "deliverables", "deliverable_refs", "task_cancellation", "task_cancellation_applied", "cancel_reason", "cancelled_at"} {
		if value, exists := main[field]; exists && taskStatusIsTerminal(status) {
			previous[field] = value
			delete(main, field)
		}
	}
	amendments[round] = previous
	main["status"], main["tasks"], main["task_attempts"] = "in_progress", nodes, attempts
	main["task_plan_amendments"], main["task_rework_id"], main["task_correction_id"] = amendments, round, round
	for _, kind := range []string{"ready", "completed"} {
		delete(coordinationMap(main, "task_notifications"), kind)
	}
	return true
}

// Main amendments append work. Replaying the old DAG would dispatch a
// second copy without removing any of the original steps.
func conflictingCorrectionStep(main map[string]any, status string, added []taskPlanNode) string {
	if taskStatusIsTerminal(status) {
		return ""
	}
	active := map[string]bool{}
	nodes, _ := main["tasks"].([]any)
	for _, raw := range nodes {
		step, _ := raw.(map[string]any)
		if !taskStatusIsTerminal(coordinationString(step, "status")) {
			active[coordinationString(step, "step_id")] = true
			active[coordinationString(step, "correction_local_id")] = true
		}
	}
	for _, node := range added {
		if active[node.ID] {
			return node.ID
		}
	}
	return ""
}
