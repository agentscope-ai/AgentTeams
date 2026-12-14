package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

func taskRevisionID(team, id, actor string, input taskAmendRequest) string {
	identity, _ := json.Marshal([]any{"amend-plan", team, id, actor, input})
	sum := sha256.Sum256(identity)
	return hex.EncodeToString(sum[:])
}

// amendTaskPlan retires unfinished work without inventing a candidate or review.
// The same replacement DAG machinery retains history and reconnects consumers.
// false asks the caller to reread after a competing execution/storage CAS.
func (h *TaskHandler) amendTaskPlan(w http.ResponseWriter, r *http.Request, key, team string, body []byte, task, main map[string]any, input taskAmendRequest) bool {
	caller := authpkg.CallerFromContext(r.Context())
	revision := taskReview{ID: taskRevisionID(team, coordinationString(task, "task_id"), caller.Username, input), Status: "revision", Actor: "leader:" + caller.Username,
		Remove: input.Remove, Note: input.Note, ReplacementSpec: input.Spec, ReplacementNodes: input.ReplacementNodes}
	if input.Remove {
		revision.SubmissionID = coordinationString(task, "submission_id")
	}
	saved := coordinationMap(task, "task_revision")
	if saved != nil {
		if saved["id"] != revision.ID {
			writeError(w, 409, "execution already revised; amend its current replacement instead")
			return true
		}
	} else {
		status := coordinationString(task, "status")
		if !input.Remove && status != "planned" && status != "assigned" && status != "in_progress" {
			writeError(w, 409, "use the exact candidate review to revise submitted or blocked work")
			return true
		}
		if input.Remove && !canRetireStep(main, task) {
			writeError(w, 409, "retain required dependencies and finish active work before retiring a step")
			return true
		}
		if h.coordination == nil {
			writeError(w, 503, "task coordination unavailable")
			return true
		}
		leader, err := h.coordination.worker(r.Context(), caller.Username)
		if err != nil {
			writeError(w, 403, "registered Leader required")
			return true
		}
		if !h.validatePlanAssignees(w, r, input.ReplacementNodes, leader.Name) {
			return true
		}
		var execution taskExecution
		encoded, _ := json.Marshal(task["execution"])
		if json.Unmarshal(encoded, &execution) != nil || unresolvedOperation(execution.Checkpoint) {
			writeError(w, 409, "current tool operation must be verified before replacing its execution")
			return true
		}
		if err := applyTaskReplacement(main, task, revision); err != nil {
			writeError(w, 409, err.Error())
			return true
		}
		preview, _ := json.Marshal(main)
		if len(preview) > taskMetaCommitMaxBytes {
			writeError(w, 413, "replacement exceeds main task record limit")
			return true
		}
		if !input.Remove {
			if _, exists := task["original_spec"]; !exists {
				task["original_spec"] = task["spec"]
			}
			task["spec"] = input.Spec
		}
		if input.Remove && status == "submitted" {
			task["reviewed_at"] = time.Now().UTC().Format(time.RFC3339Nano)
			supersedeApproval(task)
		}
		task["status"], task["task_revision"] = "revision", revision
		appendTaskOperationHistory(task, status, "revision", "amend: "+input.Note, authzActor(caller))
		next, _ := json.Marshal(task)
		strict := h.oss.(conditionalWriter)
		if err := strict.PutObjectIfMatchStrict(r.Context(), key, next, contentETag(body)); errors.Is(err, oss.ErrPreconditionFailed) {
			return false
		} else if err != nil {
			writeError(w, 503, "execution amendment unavailable")
			return true
		}
	}
	main, err := h.projectTaskReview(r.Context(), key, task, revision)
	projection, dispatch := "applied", "ready"
	if err != nil {
		projection, dispatch = "pending", "pending"
	} else if err := h.reconcileTaskPlan(r.Context(), path.Join(path.Dir(path.Dir(key)), coordinationString(main, "task_id"), "meta.json")); err != nil {
		log.Printf("task amend plan reconcile failed: %v", err)
		dispatch = "pending"
	}
	action := "The original execution is retained as a revision. Continue with its replacement nodes; do not submit the retired node."
	if input.Remove {
		action = "Check the current plan. Removal retains history and transfers prerequisites to downstream nodes."
	}
	httputil.WriteJSON(w, 200, map[string]any{"task": publicTaskResource(coordinationString(task, "task_id"), team, task),
		"effect": "committed", "amendment": revision, "mainProjection": projection, "dispatchStatus": dispatch,
		"nextAction": action})
	return true
}

func canRemoveUnstartedTask(task map[string]any) bool {
	return task["status"] == "planned" && task["execution"] == nil && task["task_notifications"] == nil && task["task_submission"] == nil && task["task_handoff"] == nil && task["task_review"] == nil && task["decision_class"] != "r1" && task["decisionClass"] != "r1"
}

// Retirement never accepts a candidate or releases work gated on its result.
// For a submitted step, first replan dependent work or submit a revision.
func canRetireStep(main, child map[string]any) bool {
	if canRemoveUnstartedTask(child) {
		return true
	}
	if child["status"] != "submitted" || child["task_review"] != nil || child["task_revision"] != nil || child["task_cancellation"] != nil || child["task_handoff"] != nil || coordinationString(child, "submission_id") == "" {
		return false
	}
	return independentStep(main, child)
}

func independentStep(main, child map[string]any) bool {
	id := coordinationString(child, "task_id")
	nodes, _ := main["tasks"].([]any)
	if len(nodes) < 2 || !taskReviewMembership(main, child) {
		return false
	}
	for _, item := range nodes {
		n, _ := item.(map[string]any)
		if n["parent_task_id"] == id {
			return false
		}
		var deps []string
		raw, _ := json.Marshal(n["depends_on"])
		if json.Unmarshal(raw, &deps) != nil {
			return false
		}
		for _, dep := range deps {
			if dep == id {
				return false
			}
		}
	}
	return true
}
