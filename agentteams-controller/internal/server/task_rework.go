package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

type taskReworkRequest struct {
	SubmissionID string `json:"submissionId"`
	Spec         string `json:"spec"`
	Note         string `json:"note"`
}

// ReworkTask reopens the selected accepted step and its consumers. The plan
// keeps its step identities while fresh execution IDs fence the previous work.
func (h *TaskHandler) ReworkTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var input taskReworkRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, taskMetaCommitMaxBytes))
	decoder.DisallowUnknownFields()
	var extra any
	if !isSafeTaskID(id) || decoder.Decode(&input) != nil || decoder.Decode(&extra) != io.EOF ||
		strings.TrimSpace(input.SubmissionID) == "" || strings.TrimSpace(input.Spec) == "" || strings.TrimSpace(input.Note) == "" {
		writeError(w, 400, "execution id, accepted submission id, correction requirements and reason required")
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil || caller.Role != authpkg.RoleTeamLeader {
		writeError(w, 403, "assigned Team Leader required")
		return
	}
	key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
	if !ok {
		return
	}
	strict, ok := h.oss.(conditionalWriter)
	if !ok || h.coordination == nil {
		writeError(w, 503, "conditional task storage required")
		return
	}
	child, err := h.coordination.read(r.Context(), key)
	if err != nil {
		writeError(w, 503, "execution snapshot unavailable")
		return
	}
	mainID := coordinationString(child, "main_task_id")
	if child["task_id"] != id || child["task_kind"] != "execution" || !isSafeTaskID(mainID) ||
		child["submission_id"] != input.SubmissionID || !taskResultCompleted(child) {
		writeError(w, 409, "rework requires the selected execution's accepted submission")
		return
	}
	mainKey := path.Join(path.Dir(path.Dir(key)), mainID, "meta.json")
	reworkID := reworkIntentID(mainID, id, input)
	for attempt := 0; attempt < 3; attempt++ {
		main, _, _, body, err := h.readTaskPlan(r.Context(), mainKey, "")
		if err != nil || main["task_id"] != mainID {
			writeError(w, 503, "main task plan unavailable")
			return
		}
		if !h.ownsMainTask(w, r, main) {
			return
		}
		if rejectSupersededChange(w, main, reworkID) {
			return
		}
		archived := coordinationMap(coordinationMap(main, "task_attempts"), id)
		if archived["rework_id"] != reworkID {
			if main["status"] != "in_progress" || !taskReviewMembership(main, child) {
				writeError(w, 409, "selected execution is no longer current in an active plan")
				return
			}
			if !h.taskExecutionAdmission(w, r, mainKey, main) {
				return
			}
			if err := h.reworkTaskPlan(r.Context(), mainKey, main, id, reworkID, input); err != nil {
				writeError(w, 409, err.Error())
				return
			}
			appendTaskOperationHistory(main, "in_progress", "in_progress", "rework "+id+": "+input.Note, authzActor(caller))
			next, _ := json.Marshal(main)
			if len(next) > taskMetaCommitMaxBytes {
				writeError(w, 413, "rework exceeds main task record limit")
				return
			}
			if err := strict.PutObjectIfMatchStrict(r.Context(), mainKey, next, contentETag(body)); errors.Is(err, oss.ErrPreconditionFailed) {
				continue
			} else if err != nil {
				writeError(w, 503, "task rework unavailable")
				return
			}
		}
		dispatch := "ready"
		if h.reconcileTaskPlan(r.Context(), mainKey) != nil {
			dispatch = "pending"
		}
		if latest, _, _, _, err := h.readTaskPlan(r.Context(), mainKey, ""); err == nil {
			main = latest
		}
		httputil.WriteJSON(w, 200, map[string]any{"task": publicTaskResource(mainID, team, main), "reworkId": reworkID, "reworkedTaskId": id, "dispatchStatus": dispatch})
		return
	}
	writeError(w, 409, "task plan changed; reread and retry rework")
}

func (h *TaskHandler) reworkTaskPlan(ctx context.Context, mainKey string, main map[string]any, startID, reworkID string, input taskReworkRequest) error {
	items, _ := main["tasks"].([]any)
	dependencies := map[string][]string{}
	inputs := map[string][]string{}
	found := false
	for _, item := range items {
		node, _ := item.(map[string]any)
		id := coordinationString(node, "task_id")
		data, _ := json.Marshal(node["depends_on"])
		var deps []string
		if !isSafeTaskID(id) || json.Unmarshal(data, &deps) != nil {
			return fmt.Errorf("invalid task plan dependencies")
		}
		if id == startID {
			found = node["status"] == "completed" && node["submission_id"] == input.SubmissionID
		}
		data, _ = json.Marshal(node["accepted_input_ids"])
		var refs []string
		if json.Unmarshal(data, &refs) != nil {
			return fmt.Errorf("invalid accepted inputs")
		}
		inputs[id] = refs
		dependencies[id] = deps
	}
	if !found {
		return fmt.Errorf("accepted submission has not been projected to the plan")
	}
	affected := map[string]string{startID: reworkExecutionID(reworkID, startID)}
	for changed := true; changed; {
		changed = false
		for id, deps := range dependencies {
			if affected[id] != "" {
				continue
			}
			for _, dep := range append(deps, inputs[id]...) {
				if affected[dep] != "" {
					affected[id] = reworkExecutionID(reworkID, id)
					changed = true
					break
				}
			}
		}
	}
	attempts := coordinationMap(main, "task_attempts")
	if attempts == nil {
		attempts = map[string]any{}
	}
	for i, item := range items {
		old := item.(map[string]any)
		id := coordinationString(old, "task_id")
		replacementID := affected[id]
		if replacementID == "" {
			continue
		}
		next := maps.Clone(old)
		previous, err := h.coordination.read(ctx, path.Join(path.Dir(path.Dir(mainKey)), id, "meta.json"))
		if err != nil && !(old["status"] == "planned" && errors.Is(err, os.ErrNotExist)) {
			return fmt.Errorf("previous execution %s unavailable: %w", id, err)
		}
		// In-place amendments live on the execution. Preserve them for every
		// affected step, including consumers, without inheriting run receipts.
		if previous != nil {
			if previous["task_id"] != id || previous["main_task_id"] != main["task_id"] || previous["assigned_to"] != old["assigned_to"] || previous["task_plan_id"] != coordinationMap(main, "task_plan")["id"] {
				return fmt.Errorf("previous execution %s no longer matches the plan", id)
			}
			if spec := coordinationString(previous, "spec"); spec != "" {
				next["spec"] = spec
			}
		}
		if class := coordinationString(previous, "decision_class"); class != "" {
			next["decision_class"] = class
		}
		old["rework_id"], old["rework_to"] = reworkID, replacementID
		attempts[id] = old
		next["task_id"], next["status"], next["rework_of"] = replacementID, "planned", id
		delete(next, "submission_id")
		delete(next, "review_id")
		delete(next, "revision_of")
		delete(next, "revision_spec")
		deps := dependencies[id]
		for j, dep := range deps {
			if fresh := affected[dep]; fresh != "" {
				deps[j] = fresh
			}
		}
		// A replayed producer has no frozen output yet. Its consumers must
		// wait for the replacement, while unrelated inputs stay frozen.
		delete(next, "accepted_input_ids")
		var retained []string
		for _, source := range inputs[id] {
			if fresh := affected[source]; fresh != "" {
				deps = append(deps, fresh)
			} else {
				retained = append(retained, source)
			}
		}
		if len(retained) > 0 {
			next["accepted_input_ids"] = retained
		}
		next["depends_on"] = deps
		if id == startID {
			// Carry the original contract plus the latest complete correction.
			// An explicit amendment supersedes the previous contract.
			base := coordinationString(next, "spec")
			if prior := coordinationString(old, "rework_base_spec"); prior != "" && base == coordinationString(old, "spec") {
				base = prior
			}
			next["rework_base_spec"] = base
			next["spec"] = base + "\n\n# Rework requirements\n" + input.Spec + "\n\nReason: " + input.Note
		}
		items[i] = next
	}
	main["task_attempts"] = attempts
	main["task_rework_id"] = reworkID
	delete(coordinationMap(main, "task_notifications"), "ready")
	return nil
}

func reworkExecutionID(reworkID, previousID string) string {
	digest := sha256.Sum256([]byte(reworkID + ":" + previousID))
	return fmt.Sprintf("exec-%x", digest[:16])
}

func reworkIntentID(mainID, id string, input taskReworkRequest) string {
	identity, _ := json.Marshal([]any{"rework", mainID, id, input})
	return fmt.Sprintf("%x", sha256.Sum256(identity))
}

// A reworked execution remains readable as history, but cannot be recovered
// into an active turn once the main plan points at another execution.
func (h *TaskHandler) taskExecutionSuperseded(ctx context.Context, key string, task map[string]json.RawMessage) (bool, error) {
	return h.checkTaskExecution(ctx, key, task, false)
}

var errMainPaused = errors.New("main task paused")

func (h *TaskHandler) checkTaskExecution(ctx context.Context, key string, task map[string]json.RawMessage, requireActive bool) (bool, error) {
	var mainID, planID string
	_ = json.Unmarshal(task["task_plan_id"], &planID)
	_ = json.Unmarshal(task["main_task_id"], &mainID)
	if planID == "" || mainID == "" {
		return false, nil
	}
	if !isSafeTaskID(mainID) {
		return false, fmt.Errorf("invalid main task identity")
	}
	main, _, _, _, err := h.readTaskPlan(ctx, path.Join(path.Dir(path.Dir(key)), mainID, "meta.json"), planID)
	if err != nil {
		return false, err
	}
	if requireActive && persistPaused(main) {
		return false, errMainPaused
	}
	attempt := coordinationMap(coordinationMap(main, "task_attempts"), path.Base(path.Dir(key)))
	return coordinationString(attempt, "rework_to") != "", nil
}
