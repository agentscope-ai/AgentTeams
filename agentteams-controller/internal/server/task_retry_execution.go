package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// RetryTaskExecution retires one running assignment. Only the owning Leader
// can append recovery instructions. Dependencies, assignee and approvals stay fixed.
func (h *ProjectHandler) RetryTaskExecution(w http.ResponseWriter, r *http.Request) {
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil || (caller.Role != authpkg.RoleAdmin && caller.Role != authpkg.RoleHuman && caller.Role != authpkg.RoleTeamLeader) {
		writeError(w, 403, "administrator, team admin or leader required")
		return
	}
	id := r.PathValue("id")
	var input struct {
		MainTaskID   string `json:"mainTaskId"`
		Generation   uint64 `json:"generation"`
		Instructions string `json:"instructions,omitempty"`
		Reason       string `json:"reason"`
		ReviewToken  string `json:"reviewToken,omitempty"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, taskMetaCommitMaxBytes))
	decoder.DisallowUnknownFields()
	var extra any
	if !isSafeTaskID(id) || strings.TrimSpace(r.URL.Query().Get("team")) == "" ||
		decoder.Decode(&input) != nil || decoder.Decode(&extra) != io.EOF ||
		!isSafeTaskID(input.MainTaskID) || input.Generation == 0 || strings.TrimSpace(input.Reason) == "" {
		writeError(w, 400, "team, execution id, main task id, generation and retry reason required")
		return
	}
	input.Reason = strings.TrimSpace(input.Reason)
	input.Instructions = strings.TrimSpace(input.Instructions)
	if input.ReviewToken != "" && (caller.Role != authpkg.RoleTeamLeader || input.Instructions != "") {
		writeError(w, 403, "only the owning leader can request blocker review without replacement instructions")
		return
	}
	if input.Instructions != "" && caller.Role != authpkg.RoleTeamLeader {
		writeError(w, 403, "only the owning leader may add recovery instructions")
		return
	}
	key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
	if !ok {
		return
	}
	strict, ok := h.oss.(conditionalWriter)
	if !ok || h.coordination == nil {
		writeError(w, 503, "conditional task storage and coordination required")
		return
	}
	actor := "admin:" + authzActor(caller)
	if caller.Role != authpkg.RoleAdmin {
		// The task lookup checks team scope. Membership alone cannot authorize a retry.
		reader := h.configReader
		if reader == nil {
			reader = h.client
		}
		var teams v1beta1.TeamList
		if err := reader.List(r.Context(), &teams, client.InNamespace(h.namespace)); err != nil {
			writeError(w, 503, "cannot verify team ownership")
			return
		}
		var owner *v1beta1.Team
		for i := range teams.Items {
			t := &teams.Items[i]
			if t.Name != team && t.Spec.EffectiveTeamName(t.Name) != team {
				continue
			}
			if owner != nil || !t.DeletionTimestamp.IsZero() {
				writeError(w, 403, "no unique active team")
				return
			}
			owner = t
		}
		if owner == nil || caller.Username == "" || !caller.TeamMatches(owner.Name) {
			writeError(w, 403, "task team access required")
			return
		}
		if caller.Role == authpkg.RoleTeamLeader {
			leader := teamLeaderName(owner)
			if leader == "" || (leader != caller.Username && leader != caller.WorkerName) {
				writeError(w, 403, "current team leader required")
				return
			}
			actor = "leader:" + leader
		} else {
			admin := owner.Spec.Admin
			if admin == nil || admin.Name != caller.Username || caller.MatrixUserID == "" ||
				(admin.MatrixUserID != "" && admin.MatrixUserID != caller.MatrixUserID) {
				writeError(w, 403, "team admin required")
				return
			}
			actor = "team-admin:" + caller.Username
		}
	}
	revision := taskReview{
		ID:    canonicalNativeHash([]any{"retry-execution", team, id, actor, input}),
		Actor: actor, Status: "revision", Note: input.Reason,
		RetryExecution: true, RetryInstructions: input.Instructions, ReplacementSpec: "Retry the existing assignment",
	}
	body, err := h.oss.GetObject(r.Context(), key)
	var task map[string]any
	if err != nil || json.Unmarshal(body, &task) != nil {
		writeError(w, 503, "execution snapshot unavailable")
		return
	}
	if task["task_kind"] != "execution" || task["task_id"] != id || task["main_task_id"] != input.MainTaskID ||
		task["team_id"] != team || coordinationString(task, "task_plan_id") == "" {
		writeError(w, 409, "execution does not belong to this plan")
		return
	}
	mainKey := path.Join(path.Dir(path.Dir(key)), input.MainTaskID, "meta.json")
	if input.ReviewToken != "" {
		var run taskExecution
		raw, _ := json.Marshal(task["execution"])
		if json.Unmarshal(raw, &run) != nil || run.Generation != input.Generation || input.ReviewToken != blockerReviewToken(task, run) {
			writeError(w, 409, "blocker changed or is not eligible for review")
			return
		}
		h.reportExecutionBlocker(w, r, key, team, body, task, run, actor, input.Reason, false)
		return
	}
	if saved := coordinationMap(task, "task_revision"); saved != nil {
		if saved["id"] != revision.ID || task["status"] != "revision" {
			writeError(w, 409, "execution already replaced")
			return
		}
	} else {
		var execution taskExecution
		data, _ := json.Marshal(task["execution"])
		if task["status"] != "in_progress" || task["task_submission"] != nil || task["task_review"] != nil || coordinationString(task, "submission_id") != "" ||
			json.Unmarshal(data, &execution) != nil || execution.Generation != input.Generation || execution.State != "active" || execution.Interrupted != nil || execution.Verification != nil ||
			strings.HasPrefix(coordinationString(task, "session_state"), "waiting") || coordinationString(task, "session_state") == "paused" {
			writeError(w, 409, "execution changed or no longer running")
			return
		}
		if cp := execution.Checkpoint; unresolvedOperation(cp) || cp != nil && (cp.Result != nil || cp.Delivery == "pending") {
			writeError(w, 409, "verify tool effects or resolve saved results before retrying")
			return
		}
		main, plan, _, _, err := h.readTaskPlan(r.Context(), mainKey, coordinationString(task, "task_plan_id"))
		if err != nil {
			writeError(w, 503, "main plan unavailable or changed")
			return
		}
		if main["task_id"] != input.MainTaskID || main["team_id"] != team || plan.RoomID == "" ||
			main["room_id"] != plan.RoomID || task["room_id"] != plan.RoomID ||
			main["task_cancellation"] != nil || main["task_completion"] != nil || coordinationString(task, "spec") == "" {
			writeError(w, 409, "execution is not part of an active task")
			return
		}
		if !h.taskExecutionAdmission(w, r, mainKey, main) || !h.taskExecutionAdmission(w, r, key, task) {
			return
		}
		// Begin can commit the child before the plan shows in_progress.
		// A terminal plan entry must never be retired a second time.
		nodes, _ := main["tasks"].([]any)
		for _, item := range nodes {
			node, _ := item.(map[string]any)
			if node["task_id"] == id && ((node["status"] != "assigned" && node["status"] != "in_progress") ||
				coordinationString(node, "step_id") != coordinationString(task, "step_id")) {
				writeError(w, 409, "plan no longer matches the running step")
				return
			}
		}
		if err := applyTaskReplacement(main, task, revision); err != nil {
			writeError(w, 409, err.Error())
			return
		}
		preview, _ := json.Marshal(main)
		task["status"], task["task_revision"] = "revision", revision
		appendTaskOperationHistory(task, "in_progress", "revision", "retry_execution", actor)
		next, _ := json.Marshal(task)
		if len(preview) > taskMetaCommitMaxBytes || len(next) > taskMetaCommitMaxBytes {
			writeError(w, 413, "retry exceeds task record limit")
			return
		}
		// Compete with the Worker's submission/checkpoint on the exact same bytes.
		// Never apply stale operator consent to a newer snapshot after a conflict.
		if err := strict.PutObjectIfMatchStrict(r.Context(), key, next, contentETag(body)); err != nil {
			if errors.Is(err, oss.ErrPreconditionFailed) {
				writeError(w, 409, "execution changed; refresh before retrying")
			} else {
				writeError(w, 503, "retry outcome uncertain; repeat the unchanged request")
			}
			return
		}
	}
	// The durable revision also drives the existing background recovery scan.
	code, dispatch := http.StatusOK, "ready"
	if _, err := h.projectTaskReview(r.Context(), key, task, revision); err != nil || h.reconcileTaskPlan(r.Context(), mainKey) != nil {
		code, dispatch = http.StatusAccepted, "pending"
	}
	httputil.WriteJSON(w, code, map[string]string{"replacementTaskId": taskReplacementID(task, revision), "dispatchStatus": dispatch})
}
