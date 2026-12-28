package server

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

type taskAmendRequest struct {
	Title            *string        `json:"title,omitempty"`
	ResolvedBy       string         `json:"resolvedBy,omitempty"`
	Remove           bool           `json:"remove,omitempty"`
	Spec             string         `json:"spec"`
	Note             string         `json:"note"`
	ReplacementNodes []taskPlanNode `json:"replacementNodes,omitempty"`
}

// AmendTask changes the requirements of an unfinished execution, retaining its
// assignment, execution generation, outputs and history.
func (h *ProjectHandler) AmendTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var input taskAmendRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, taskMetaCommitMaxBytes))
	decoder.DisallowUnknownFields()
	var extra any
	if !isSafeTaskID(id) || decoder.Decode(&input) != nil || decoder.Decode(&extra) != io.EOF || (input.Title == nil && !input.Remove && input.ResolvedBy == "" && strings.TrimSpace(input.Spec) == "") || strings.TrimSpace(input.Note) == "" {
		writeError(w, 400, "execution task id, spec and change note required")
		return
	}
	if input.Title != nil && !input.validRename() {
		writeError(w, 400, "use a short single-line title and change note only")
		return
	}
	if input.ResolvedBy != "" && (!isSafeTaskID(input.ResolvedBy) || input.ResolvedBy == id || input.Remove || input.Spec != "" || input.ReplacementNodes != nil) {
		writeError(w, 400, "resolution requires a distinct completed execution and a note only")
		return
	}
	if input.Remove && (input.Spec != "" || input.ReplacementNodes != nil) {
		writeError(w, 400, "remove requires only a change note")
		return
	}
	if len(input.ReplacementNodes) > 0 {
		plan := taskPlanRequest{Nodes: input.ReplacementNodes}
		if err := normalizePlanNodes(&plan, true); err != nil {
			writeError(w, 400, err.Error())
			return
		}
		input.ReplacementNodes = plan.Nodes
	}
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil || caller.Role != authpkg.RoleTeamLeader {
		writeError(w, 403, "Team Leader required")
		return
	}
	key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
	if !ok {
		return
	}
	strict, ok := h.oss.(conditionalWriter)
	if !ok {
		writeError(w, 503, "conditional task storage required")
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		body, err := h.oss.GetObject(r.Context(), key)
		var task map[string]any
		if err != nil || json.Unmarshal(body, &task) != nil {
			writeError(w, 503, "execution snapshot unavailable")
			return
		}
		if input.Title != nil {
			if task["task_kind"] != "main" || task["task_id"] != id {
				writeError(w, 409, "rename requires a main task")
				return
			}
			if !h.ownsMainTask(w, r, task) {
				return
			}
			if taskDisplayTitle(task) != *input.Title {
				changes, _ := task["task_title_history"].([]any)
				changes = append(changes, map[string]any{"previous": taskDisplayTitle(task), "title": *input.Title, "actor": caller.Username, "note": input.Note, "at": time.Now().UTC()})
				task["task_title_history"] = changes
				task["task_display_title"] = *input.Title
				next, err := json.Marshal(task)
				if err != nil || len(next) > taskMetaCommitMaxBytes {
					writeError(w, 413, "task metadata too large")
					return
				}
				if err = strict.PutObjectIfMatchStrict(r.Context(), key, next, contentETag(body)); errors.Is(err, oss.ErrPreconditionFailed) {
					continue
				} else if err != nil {
					writeError(w, 503, "cannot update title")
					return
				}
			}
			httputil.WriteJSON(w, 200, map[string]any{"task": publicTaskResource(id, team, task), "effect": "committed"})
			return
		}
		if task["task_kind"] == "main" && len(input.ReplacementNodes) > 0 {
			h.amendMainTask(w, r, key, team, id, input, strict)
			return
		}
		for _, node := range input.ReplacementNodes {
			if node.AcceptedInputIDs != nil {
				writeError(w, 400, "acceptedInputIds requires a main task amendment")
				return
			}
		}
		mainID := coordinationString(task, "main_task_id")
		if task["task_kind"] != "execution" || !isSafeTaskID(mainID) {
			writeError(w, 409, "amend requires a planned execution")
			return
		}
		mainBody, err := h.oss.GetObject(r.Context(), path.Join(path.Dir(path.Dir(key)), mainID, "meta.json"))
		var main map[string]any
		if err != nil || json.Unmarshal(mainBody, &main) != nil {
			writeError(w, 503, "main task unavailable")
			return
		}
		if !h.ownsMainTask(w, r, main) {
			return
		}
		if input.ResolvedBy != "" || (input.Remove && task["status"] == "blocked") {
			mainKey := path.Join(path.Dir(path.Dir(key)), mainID, "meta.json")
			if main["task_id"] != mainID || task["task_id"] != id {
				writeError(w, 409, "invalid task identity")
				return
			}
			archived := coordinationMap(coordinationMap(main, "task_attempts"), id)
			resolution := map[string]any{"id": taskRevisionID(team, id, caller.Username, input), "remove": input.Remove, "resolvedBy": input.ResolvedBy}
			if coordinationMap(archived, "resolution")["id"] != resolution["id"] {
				if !h.taskExecutionAdmission(w, r, mainKey, main) || !h.taskExecutionAdmission(w, r, key, task) {
					return
				}
				var next map[string]any
				if !input.Remove {
					nextKey := path.Join(path.Dir(path.Dir(key)), input.ResolvedBy, "meta.json")
					data, err := h.oss.GetObject(r.Context(), nextKey)
					if err != nil || json.Unmarshal(data, &next) != nil || next["task_id"] != input.ResolvedBy {
						writeError(w, 409, "completed successor unavailable")
						return
					}
					if !h.taskExecutionAdmission(w, r, nextKey, next) {
						return
					}
				}
				if !resolveBlockedAttempt(main, task, next, input.Note, authzActor(caller)) {
					writeError(w, 409, "expected an unprotected reviewed blocker or rejected revision and valid resolution in the same active plan")
					return
				}
				coordinationMap(coordinationMap(main, "task_attempts"), id)["resolution"] = resolution
				updated, err := json.Marshal(main)
				if err != nil || len(updated) > taskMetaCommitMaxBytes {
					writeError(w, 413, "resolution exceeds task record limit")
					return
				}
				if err = strict.PutObjectIfMatchStrict(r.Context(), mainKey, updated, contentETag(mainBody)); errors.Is(err, oss.ErrPreconditionFailed) {
					continue
				} else if err != nil {
					writeError(w, 503, "resolution write uncertain")
					return
				}
			}
			if coordinationReady(main) {
				h.flushTaskNotification(r.Context(), mainKey, "ready")
			} else if main["status"] == "in_progress" {
				_ = h.reconcileTaskPlan(r.Context(), mainKey)
			}
			httputil.WriteJSON(w, 200, map[string]any{"effect": "committed", "task": publicTaskResource(id, team, task), "amendment": resolution, "ready": coordinationReady(main)})
			return
		}
		if main["status"] == "completed" || main["status"] == "cancelled" {
			writeError(w, 409, "main task is closed")
			return
		}
		if input.Remove || len(input.ReplacementNodes) > 0 {
			if h.amendTaskPlan(w, r, key, team, body, task, main, input) {
				return
			}
			continue
		}
		if task["task_plan_id"] != nil && (task["task_plan_id"] != coordinationMap(main, "task_plan")["id"] || !taskReviewMembership(main, task)) {
			writeError(w, 409, "execution is no longer in the current plan; refresh the task")
			return
		}
		status := coordinationString(task, "status")
		if status != "planned" && status != "assigned" && status != "in_progress" && status != "blocked" {
			writeError(w, 409, "submitted or completed executions require a revision")
			return
		}
		if task["spec"] != input.Spec {
			if _, exists := task["original_spec"]; !exists {
				task["original_spec"] = task["spec"]
			}
			// A Leader intervention settles only the reply actually observed.
			if reply := coordinationString(coordinationMap(coordinationMap(task, "execution"), "checkpoint"), "reply_event"); reply != "" {
				task["leader_checked_reply"] = reply
			}
			task["spec"] = input.Spec
			appendTaskOperationHistory(task, status, status, "amend: "+input.Note, authzActor(caller))
			if status != "planned" && coordinationString(task, "notifyTxn") != "" {
				// Commit the wake intent with the amendment; transport can recover
				// after a crash without issuing another assignment or execution.
				digest := sha256.Sum256(append(body, []byte(input.Spec)...))
				kind := fmt.Sprintf("amended-%x", digest[:16])
				var intents map[string]taskNotificationIntent
				encoded, _ := json.Marshal(task["task_notifications"])
				_ = json.Unmarshal(encoded, &intents)
				if intents == nil {
					intents = map[string]taskNotificationIntent{}
				}
				intents[kind] = taskNotificationIntent{Status: "pending", ActorRole: caller.Role, ActorName: caller.Username, Team: caller.Team,
					Event: coordinationEvent{Kind: "task_assigned", TaskID: id, MainTaskID: mainID, ProjectID: coordinationString(task, "project_id"), DeliveryID: coordinationString(task, "notifyTxn"), Text: input.Note}}
				task["task_notifications"] = intents
				task["amend_notification"] = kind
			}
			next, err := json.Marshal(task)
			if err != nil {
				writeError(w, 503, "execution encoding unavailable")
				return
			}
			if err = strict.PutObjectIfMatchStrict(r.Context(), key, next, contentETag(body)); errors.Is(err, oss.ErrPreconditionFailed) {
				continue
			} else if err != nil {
				writeError(w, 503, "execution amendment unavailable")
				return
			}
		}
		result := map[string]any{"task": publicTaskResource(id, team, task), "effect": "committed"}
		if kind := coordinationString(task, "amend_notification"); kind != "" {
			result["notification"] = h.flushTaskNotification(r.Context(), key, kind)
		}
		httputil.WriteJSON(w, 200, result)
		return
	}
	writeError(w, 409, "execution changed; reread and retry amendment")
}

func (input taskAmendRequest) validRename() bool {
	if input.Title == nil || input.Spec != "" || input.Remove || input.ReplacementNodes != nil || input.ResolvedBy != "" || strings.TrimSpace(input.Note) == "" || len(input.Note) > 4096 {
		return false
	}
	title := *input.Title
	return title != "" && title == strings.TrimSpace(title) && utf8.RuneCountInString(title) <= 200 && strings.IndexFunc(title, unicode.IsControl) < 0 && !strings.ContainsAny(title, "\u2028\u2029")
}
