package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

// A separate framework ledger fences ambiguous canonical CLI calls without
// blocking their own Task transactions with a generic started operation.
type canonicalNativeOperation struct {
	RenameTitle     string         `json:"rename_title,omitempty"`
	sourceActor     string         // Current authenticated Matrix identity, resolved for this request only.
	Generation      uint64         `json:"generation,omitempty"`
	Action          string         `json:"action"`
	SourceEventID   string         `json:"source_event_id,omitempty"`
	SubmissionID    string         `json:"submission_id,omitempty"`
	RevisionID      string         `json:"revision_id,omitempty"`
	ReworkID        string         `json:"rework_id,omitempty"`
	CorrectionID    string         `json:"correction_id,omitempty"`
	CompletionRound string         `json:"completion_round,omitempty"`
	ID              string         `json:"id"`
	Intent          string         `json:"intent"`
	State           string         `json:"state"`
	TaskKey         string         `json:"task_key,omitempty"`
	TaskID          string         `json:"task_id,omitempty"`
	Team            string         `json:"team,omitempty"`
	Result          map[string]any `json:"result,omitempty"`
}
type canonicalNativeRequest struct {
	// A separate wire field lets older strict decoders decline this optional
	// request before opening a ledger entry for the main task.
	OptionalIntermediate bool              `json:"optionalIntermediate,omitempty"`
	Mode                 string            `json:"mode"`
	Arguments            map[string]any    `json:"arguments"`
	ContentFingerprints  map[string]string `json:"contentFingerprints,omitempty"`
	OperationID          string            `json:"operationId,omitempty"`
	Result               map[string]any    `json:"result,omitempty"`
}

func canonicalNativeHash(value any) string {
	data, _ := json.Marshal(value)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func canonicalNativeLedgerKey(actor []string) string {
	return "control/task-native/" + canonicalNativeHash(actor) + ".json"
}

func (h *TaskHandler) nativeOperationScope(w http.ResponseWriter, r *http.Request, input canonicalNativeRequest) (string, canonicalNativeOperation, bool) {
	caller := authpkg.CallerFromContext(r.Context())
	scope := canonicalNativeOperation{Action: coordinationString(input.Arguments, "action"), SubmissionID: coordinationString(input.Arguments, "submissionId")}
	if caller == nil || (caller.Role != authpkg.RoleManager && caller.Role != authpkg.RoleTeamLeader && caller.Role != authpkg.RoleWorker) || (caller.ServiceAccountNamespace != "" && caller.ServiceAccountNamespace != h.namespace) {
		writeError(w, 403, "registered Task actor required")
		return "", scope, false
	}
	actor := []string{h.namespace, caller.Role, caller.Username}
	if caller.Role != authpkg.RoleManager {
		if h.coordination == nil {
			writeError(w, 503, "registered Task actor unavailable")
			return "", scope, false
		}
		worker, err := h.coordination.worker(r.Context(), caller.Username)
		if err != nil {
			writeError(w, 403, "registered Task actor required")
			return "", scope, false
		}
		actor[1], actor[2] = "worker", worker.Name
		state, _, err := (&service.WorkerMatrixStore{Storage: h.oss}).Load(r.Context(), worker.Spec.EffectiveWorkerName(worker.Name))
		process := r.Header.Get("X-AgentTeams-Process-ID")
		if err != nil {
			writeError(w, 503, "registered native start unavailable")
			return "", scope, false
		}
		if process == "" || state.ActiveStart.ProcessID != process || state.ActiveStart.InstanceID == "" {
			writeError(w, 409, "native process was replaced")
			return "", scope, false
		}
		if input.Mode == "begin" && scope.Action == "plan" && caller.Role == authpkg.RoleTeamLeader {
			nodes, _ := input.Arguments["nodes"].([]any)
			for _, raw := range nodes {
				node, _ := raw.(map[string]any)
				assignee := strings.TrimPrefix(strings.TrimSpace(coordinationString(node, "assignedTo")), "user:")
				if assignee == worker.Name || assignee == worker.Spec.EffectiveWorkerName(worker.Name) ||
					(worker.Status.MatrixUserID != "" && assignee == worker.Status.MatrixUserID) {
					httputil.WriteJSON(w, 403, map[string]any{
						"ok": false, "effect": "none", "error": "invalid_task_plan_assignee",
						"message": "Choose an independent registered Worker from your Team for the self-assigned node.",
					})
					return "", scope, false
				}
			}
		}
	}
	if coordinationString(input.Arguments, "action") == "create" {
		source := coordinationMap(input.Arguments, "_nativeSource")
		event, room, user := coordinationString(source, "eventId"), coordinationString(source, "roomId"), coordinationString(source, "userId")
		if (caller.Role != authpkg.RoleManager && caller.Role != authpkg.RoleTeamLeader) || !strings.HasPrefix(event, "$") || !strings.HasPrefix(room, "!") || !strings.HasPrefix(user, "@") || h.coordination == nil {
			writeError(w, 403, "verified original request required")
			return "", scope, false
		}
		actorName := actor[2]
		if caller.Role == authpkg.RoleManager {
			manager, err := h.coordination.manager(r.Context(), caller.Username)
			if err != nil {
				writeError(w, 403, "registered Manager required")
				return "", scope, false
			}
			actorName = manager.Name
		}
		original, status := h.coordination.taskSourceRequestFor(r.Context(), taskSourceKind(caller), actorName, room, event, user)
		if status != 0 {
			writeError(w, status, "original request authority unavailable")
			return "", scope, false
		}
		actor[2] = actorName
		// Source scope deliberately excludes Leader/arguments: changing the model's
		// proposed plan or dispatch target cannot evade an unresolved source call.
		actor = append(actor, "source", room, user, event)
		scope.SourceEventID = event
		scope.sourceActor = actorName
		if input.Mode == "begin" {
			related, _ := source["relatedSources"].([]any)
			if len(related) > 50 {
				writeError(w, http.StatusBadRequest, "too many related request sources")
				return "", scope, false
			}
			for _, raw := range related {
				id, _ := raw.(string)
				if !strings.HasPrefix(id, "$") || id == event {
					writeError(w, http.StatusBadRequest, "distinct related request event IDs required")
					return "", scope, false
				}
				body, status := h.coordination.taskSourceRequestFor(r.Context(), taskSourceKind(caller), actorName, room, id, user)
				if status != 0 {
					writeError(w, status, "related request authority unavailable")
					return "", scope, false
				}
				if body == original {
					httputil.WriteJSON(w, http.StatusConflict, map[string]any{"ok": false, "effect": "none", "error": "repeated_task_request", "message": repeatedTaskRequestMessage})
					return "", scope, false
				}
			}
			resolved, status, message := h.resolveTaskHandoff(r.Context(), caller, coordinationString(input.Arguments, "leader"), event, room, user, "")
			if status != 0 {
				httputil.WriteJSON(w, status, map[string]any{"ok": false, "effect": "none", "error": "invalid_task_handoff", "message": message})
				return "", scope, false
			}
			scope.TaskID = sourceMainTaskID(resolved.ActorName, resolved.StorageTeam, resolved.RecipientName, event)
			scope.Team = resolved.StorageTeam
			scope.TaskKey = path.Join("teams", scope.Team, "shared/tasks", scope.TaskID, "meta.json")
		}
	} else {
		id := coordinationString(input.Arguments, "taskId")
		if !isSafeTaskID(id) {
			writeError(w, 400, "valid task identity required")
			return "", scope, false
		}
		if team := coordinationString(input.Arguments, "team"); team != "" {
			query := r.URL.Query()
			query.Set("team", team)
			r.URL.RawQuery = query.Encode()
		}
		key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
		if !ok {
			return "", scope, false
		}
		scope.TaskID, scope.Team, scope.TaskKey = id, team, key
		// Read the execution generation through the state backend seam
		// (task/v1 design, the recovery cutover pattern): the file backend reads the same
		// OSS object as before; the R1 backend reconstructs the document
		// from the service row, where task documents live on cutover
		// stacks and the OSS object never exists.
		raw, _, err := h.taskState.ReadTask(r.Context(), key)
		var task struct {
			Kind         string      `json:"task_kind"`
			MainTaskID   string      `json:"main_task_id"`
			PlanID       string      `json:"task_plan_id"`
			Status       string      `json:"status"`
			SubmissionID string      `json:"submission_id"`
			ResultStatus string      `json:"result_status"`
			CorrectionID string      `json:"task_correction_id"`
			Revision     *taskReview `json:"task_revision"`
			Execution    struct {
				Generation uint64 `json:"generation"`
			} `json:"execution"`
		}
		if err != nil || json.Unmarshal(raw, &task) != nil {
			writeError(w, 503, "Task execution authority unavailable")
			return "", scope, false
		}
		if input.Mode == "begin" && scope.Action == "accept" && caller.Role == authpkg.RoleTeamLeader &&
			task.Kind == "execution" && task.Status == "submitted" &&
			scope.SubmissionID != "" && scope.SubmissionID == task.SubmissionID {
			if task.ResultStatus != "" && !taskReviewCanAcceptResult(task.ResultStatus) {
				httputil.WriteJSON(w, http.StatusConflict, map[string]any{"ok": false, "effect": "none",
					"error": "invalid_task_target", "message": "This candidate requires rejection or revision. Accept requires a successful result."})
				return "", scope, false
			}
			var record map[string]any
			if json.Unmarshal(raw, &record) != nil {
				writeError(w, 503, "task unavailable")
				return "", scope, false
			}
			if humanReviewState(record) == "rejected" {
				httputil.WriteJSON(w, 409, map[string]any{"ok": false, "effect": "none", "error": "invalid_task_target", "humanApproval": "rejected", "message": "The Human declined this submission. Do not accept it."})
				return "", scope, false
			}
			if humanReviewState(record) == "pending" {
				httputil.WriteJSON(w, 409, map[string]any{"ok": false, "effect": "none", "error": "invalid_task_target", "humanApproval": "pending",
					"message": "Human approval is pending for this submission. Present the preview and ask for approval. Do not retry accept until approved. You may reject with corrections."})
				return "", scope, false
			}
		}
		if input.Mode == "begin" && scope.Action == "amend" {
			var amendment taskAmendRequest
			encoded, _ := json.Marshal(input.Arguments)
			if json.Unmarshal(encoded, &amendment) != nil {
				writeError(w, 400, "invalid amendment")
				return "", scope, false
			}
			if amendment.Title != nil {
				if task.Kind != "main" || !amendment.validRename() {
					writeError(w, 400, "use main task title and note alone")
					return "", scope, false
				}
				var main map[string]any
				if json.Unmarshal(raw, &main) != nil {
					writeError(w, 503, "invalid task")
					return "", scope, false
				}
				if !h.ownsMainTask(w, r, main) {
					return "", scope, false
				}
				scope.RenameTitle = *amendment.Title
			} else if task.Kind == "main" {
				if len(amendment.ReplacementNodes) == 0 {
					httputil.WriteJSON(w, http.StatusConflict, map[string]any{"ok": false, "effect": "none", "error": "invalid_task_target",
						"message": "amend requires an execution node for a spec update; supply replacementNodes to add a correction to a planned main Task"})
					return "", scope, false
				}
				plan := taskPlanRequest{Nodes: amendment.ReplacementNodes}
				if err := normalizePlanNodes(&plan, true); err != nil {
					httputil.WriteJSON(w, http.StatusConflict, map[string]any{"ok": false, "effect": "none", "error": "invalid_task_target", "message": err.Error()})
					return "", scope, false
				}
				amendment.ReplacementNodes = plan.Nodes
				scope.CorrectionID = mainTaskAmendmentID(id, amendment)
				var main map[string]any
				if json.Unmarshal(raw, &main) != nil {
					writeError(w, 503, "main Task snapshot unavailable")
					return "", scope, false
				}
				if !h.ownsMainTask(w, r, main) {
					return "", scope, false
				}
				if rejectSupersededChange(w, main, scope.CorrectionID) {
					return "", scope, false
				}
				// A committed correction remains recoverable even after its inputs change.
				if coordinationMap(main, "task_plan_amendments")[scope.CorrectionID] == nil {
					if _, valid := correctionInputs(main, plan.Nodes); !valid {
						httputil.WriteJSON(w, 409, map[string]any{"ok": false, "effect": "none", "error": "invalid_task_target", "message": "Refresh the main Task with task get. Use only current completed nodes' taskId values in acceptedInputIds, never step IDs or archived executions."})
						return "", scope, false
					}
					if conflictingCorrectionStep(main, task.Status, plan.Nodes) != "" {
						httputil.WriteJSON(w, 409, map[string]any{"ok": false, "effect": "none", "error": "invalid_task_target", "message": "This correction step is already active. Read the current plan and follow the existing execution."})
						return "", scope, false
					}
				}
			} else if task.Kind == "execution" && (amendment.Remove || len(amendment.ReplacementNodes) > 0) {
				if amendment.Remove && (amendment.Spec != "" || amendment.ReplacementNodes != nil) {
					writeError(w, 400, "remove requires only a change note")
					return "", scope, false
				}
				if !amendment.Remove {
					plan := taskPlanRequest{Nodes: amendment.ReplacementNodes}
					if err := normalizeTaskPlan(&plan); err != nil {
						writeError(w, 400, err.Error())
						return "", scope, false
					}
					amendment.ReplacementNodes = plan.Nodes
				}
				scope.RevisionID = taskRevisionID(team, id, caller.Username, amendment)
			}
			resolution := task.Kind == "execution" && task.PlanID != "" && caller.Role == authpkg.RoleTeamLeader &&
				((task.Status == "blocked" && (amendment.Remove || amendment.ResolvedBy != "")) ||
					(task.Status == "revision" && task.ResultStatus == "REVISION_NEEDED" && !amendment.Remove && amendment.ResolvedBy != ""))
			if resolution {
				scope.RevisionID = taskRevisionID(team, id, caller.Username, amendment)
			}
			replay := task.Status == "revision" && task.Revision != nil && scope.RevisionID != "" && task.Revision.ID == scope.RevisionID && caller.Role == authpkg.RoleTeamLeader
			if task.Kind == "execution" && !replay && task.PlanID != "" && isSafeTaskID(task.MainTaskID) {
				main, _, _, _, err := h.readTaskPlan(r.Context(), path.Join(path.Dir(path.Dir(key)), task.MainTaskID, "meta.json"), task.PlanID)
				var child map[string]any
				if err != nil || json.Unmarshal(raw, &child) != nil {
					writeError(w, 503, "current plan unavailable")
					return "", scope, false
				}
				if resolution {
					replay = coordinationMap(coordinationMap(coordinationMap(main, "task_attempts"), id), "resolution")["id"] == scope.RevisionID
				}
				if amendment.Remove && !resolution && !canRetireStep(main, child) {
					httputil.WriteJSON(w, 409, map[string]any{"ok": false, "effect": "none", "error": "invalid_task_target", "message": "retain required dependencies and finish active work before retiring a step"})
					return "", scope, false
				}
				if !replay && !taskReviewMembership(main, child) {
					httputil.WriteJSON(w, 409, map[string]any{"ok": false, "effect": "none", "error": "invalid_task_target", "message": "execution is no longer in the current plan; refresh the task"})
					return "", scope, false
				}
			}
			if task.Kind == "execution" && !replay && !resolution && !(amendment.Remove && task.Status == "submitted") && (task.Status == "submitted" || taskStatusIsTerminal(task.Status)) {
				httputil.WriteJSON(w, http.StatusConflict, map[string]any{"ok": false, "effect": "none", "error": "invalid_task_target",
					"message": "execution already submitted or closed; use an exact candidate review, rework, or amend the main Task with correction nodes"})
				return "", scope, false
			}
		}
		if input.Mode == "begin" && scope.Action == "rework" && (caller.Role != authpkg.RoleTeamLeader || task.Kind != "execution" || task.Status != "completed" || !isSafeTaskID(task.MainTaskID) || scope.SubmissionID == "" || scope.SubmissionID != task.SubmissionID) {
			httputil.WriteJSON(w, http.StatusConflict, map[string]any{"ok": false, "effect": "none", "error": "invalid_task_target",
				"message": "rework requires the assigned Leader and the exact accepted execution submission"})
			return "", scope, false
		}
		if scope.Action == "rework" {
			scope.ReworkID = reworkIntentID(task.MainTaskID, id, taskReworkRequest{
				SubmissionID: scope.SubmissionID, Spec: coordinationString(input.Arguments, "spec"), Note: coordinationString(input.Arguments, "note"),
			})
			if input.Mode == "begin" {
				mainKey := path.Join(path.Dir(path.Dir(key)), task.MainTaskID, "meta.json")
				main, _, _, _, err := h.readTaskPlan(r.Context(), mainKey, "")
				var child map[string]any
				if err != nil || main["task_id"] != task.MainTaskID || json.Unmarshal(raw, &child) != nil {
					writeError(w, 503, "current plan unavailable")
					return "", scope, false
				}
				if !h.ownsMainTask(w, r, main) {
					return "", scope, false
				}
				if rejectSupersededChange(w, main, scope.ReworkID) {
					return "", scope, false
				}
				archived := coordinationMap(coordinationMap(main, "task_attempts"), id)
				if archived["rework_id"] != scope.ReworkID && (main["status"] != "in_progress" || !taskReviewMembership(main, child)) {
					httputil.WriteJSON(w, 409, map[string]any{"ok": false, "effect": "none", "error": "invalid_task_target", "message": "This execution is no longer current in an active plan. Refresh the main Task and use the current completed taskId and its exact submissionId."})
					return "", scope, false
				}
			}
		}
		scope.Generation = task.Execution.Generation
		if scope.Action == "complete" || scope.Action == "get" {
			scope.CompletionRound = task.CorrectionID
		}
		actor = append(actor, "task", team, id)
		// An uncertain optional upload must never reserve the task's submit
		// or recovery slot. Keep its own receipt and no-replay protection.
		if input.OptionalIntermediate && scope.Action == "files_put" && input.Arguments["kind"] == "intermediate" {
			actor = append(actor, "optional-intermediate", canonicalNativeHash(scope.Generation))
		}
		if scope.Action == "force_finish" {
			var main map[string]any
			if task.Kind != "main" || json.Unmarshal(raw, &main) != nil {
				writeError(w, 409, "force_finish requires a main task")
				return "", scope, false
			}
			if !h.ownsMainTask(w, r, main) {
				return "", scope, false
			}
			// A lost plan or completion receipt must not block forced completion. Keep
			// that ledger intact and isolate each reopened task round.
			actor = append(actor, "force_finish", task.CorrectionID)
		}
	}
	return canonicalNativeLedgerKey(actor), scope, true
}

func (h *TaskHandler) nativeOperationAuthority(r *http.Request, operation canonicalNativeOperation) (map[string]any, error) {
	if operation.TaskKey == "" {
		return map[string]any{"task": nil}, nil
	}
	// Read through the state backend seam (task/v1 design, the recovery cutover
	// pattern): the file backend reads the same OSS object as before; the
	// R1 backend reconstructs the document from the service row, where
	// task documents live on cutover stacks and the OSS object never
	// exists. Without the seam the fence could never verify a committed
	// effect on an R1 stack — the create receipt dead-ended at "Task
	// receipt not durably present" and the ledger stayed poisoned
	// .
	data, _, err := h.taskState.ReadTask(r.Context(), operation.TaskKey)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{"task": nil}, nil
	}
	var record map[string]any
	if err != nil || json.Unmarshal(data, &record) != nil {
		return nil, errors.New("Task authority unavailable")
	}
	if operation.Action == "rework" {
		mainID := coordinationString(record, "main_task_id")
		if !isSafeTaskID(mainID) {
			return nil, errors.New("main task identity unavailable")
		}
		mainKey := path.Join(path.Dir(path.Dir(operation.TaskKey)), mainID, "meta.json")
		main, _, _, _, err := h.readTaskPlan(r.Context(), mainKey, "")
		if err != nil {
			return nil, err
		}
		attempt := coordinationMap(coordinationMap(main, "task_attempts"), operation.TaskID)
		return map[string]any{"task": publicTaskResource(mainID, operation.Team, main), "reworkId": coordinationString(attempt, "rework_id")}, nil
	}
	authority := map[string]any{"task": publicTaskResource(operation.TaskID, operation.Team, record)}
	if operation.RevisionID != "" && (record["status"] == "blocked" ||
		(record["status"] == "revision" && record["result_status"] == "REVISION_NEEDED" && record["task_review"] != nil)) {
		mainID := coordinationString(record, "main_task_id")
		if !isSafeTaskID(mainID) {
			return nil, errors.New("invalid main task")
		}
		main, _, _, _, err := h.readTaskPlan(r.Context(), path.Join(path.Dir(path.Dir(operation.TaskKey)), mainID, "meta.json"), coordinationString(record, "task_plan_id"))
		if err != nil {
			return nil, err
		}
		resolution := coordinationMap(coordinationMap(coordinationMap(main, "task_attempts"), operation.TaskID), "resolution")
		if resolution["id"] == operation.RevisionID {
			authority["amendment"] = resolution
		}
	}
	if operation.RevisionID != "" && coordinationMap(record, "task_revision")["id"] == operation.RevisionID && record["status"] == "revision" {
		authority["amendment"] = record["task_revision"]
	}
	if operation.CorrectionID != "" && coordinationMap(record, "task_plan_amendments")[operation.CorrectionID] != nil {
		authority["correctionId"] = operation.CorrectionID
	}
	return authority, nil
}

func (h *TaskHandler) NativeTaskOperation(w http.ResponseWriter, r *http.Request) {
	var input canonicalNativeRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, taskMetaCommitMaxBytes))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.Arguments == nil || (input.Mode != "begin" && input.Mode != "finish" && input.Mode != "unknown" && input.Mode != "admit") {
		writeError(w, 400, "valid native operation required")
		return
	}
	if input.Mode != "admit" {
		switch coordinationString(input.Arguments, "action") {
		case "create", "plan", "begin", "submit", "accept", "reject", "complete", "cancel", "force_finish", "amend", "rework", "files_put":
		default:
			writeError(w, 400, "canonical mutation required")
			return
		}
	}
	key, scope, ok := h.nativeOperationScope(w, r, input)
	if !ok {
		return
	}
	store, ok := h.oss.(interface {
		conditionalWriter
		createIfAbsentWriter
	})
	if !ok {
		writeError(w, 503, "conditional native operation storage required")
		return
	}
	data, err := h.oss.GetObject(r.Context(), key)
	absent := errors.Is(err, os.ErrNotExist)
	if err != nil && !absent {
		writeError(w, 503, "native operation ledger unavailable")
		return
	}
	var saved canonicalNativeOperation
	if !absent && (json.Unmarshal(data, &saved) != nil || saved.ID == "") {
		writeError(w, 503, "invalid native operation ledger")
		return
	}
	intent := canonicalNativeHash([]any{input.Arguments, input.ContentFingerprints, scope.Generation})
	if scope.CompletionRound != "" && scope.Action == "complete" {
		intent = canonicalNativeHash([]any{input.Arguments, input.ContentFingerprints, scope.Generation, scope.CompletionRound})
	}
	if input.Mode == "admit" || input.Mode == "begin" {
		if !absent && saved.State != "verified" {
			authority, err := h.nativeOperationAuthority(r, saved)
			if err != nil {
				writeError(w, 503, "Task authority unavailable; keep verification fence")
				return
			}
			// The main-plan CAS stores the exact change before dispatch. Recover
			// it from that record if the native tool's response was lost.
			var planChangeReceipt map[string]any
			if current, ok := authority["task"].(taskResource); ok && saved.RenameTitle != "" && current.Title == saved.RenameTitle {
				planChangeReceipt = map[string]any{"task": current, "effect": "committed"}
			} else if saved.RevisionID != "" && coordinationMap(authority, "amendment")["id"] == saved.RevisionID {
				planChangeReceipt = map[string]any{"task": authority["task"], "effect": "committed", "amendment": authority["amendment"], "mainProjection": "pending", "dispatchStatus": "pending"}
			} else if saved.CorrectionID != "" && authority["correctionId"] == saved.CorrectionID {
				planChangeReceipt = map[string]any{"task": authority["task"], "effect": "committed", "correctionId": saved.CorrectionID, "dispatchStatus": "pending"}
			} else if saved.ReworkID != "" && authority["reworkId"] == saved.ReworkID {
				planChangeReceipt = map[string]any{"task": authority["task"], "reworkId": saved.ReworkID, "reworkedTaskId": saved.TaskID, "dispatchStatus": "pending"}
			}
			if planChangeReceipt != nil {
				saved.State = "verified"
				saved.Result = planChangeReceipt
				next, _ := json.Marshal(saved)
				if err := store.PutObjectIfMatchStrict(r.Context(), key, next, contentETag(data)); err != nil {
					writeError(w, 409, "native operation changed; reread the plan change receipt")
					return
				}
				if input.Mode == "admit" {
					httputil.WriteJSON(w, 200, map[string]any{"mode": "admitted", "action": saved.Action, "result": saved.Result})
				} else if saved.Intent == intent {
					httputil.WriteJSON(w, 200, map[string]any{"mode": "recovered", "operationId": saved.ID, "result": saved.Result})
				} else {
					httputil.WriteJSON(w, 200, map[string]any{"mode": "verify", "operationId": saved.ID, "authority": authority})
				}
				return
			}
			if (saved.ReworkID != "" || saved.CorrectionID != "" || saved.RevisionID != "") && input.Mode == "begin" && saved.Intent == intent {
				// Retrying the exact request is safe before its plan CAS: even a
				// concurrent original request can commit only this same round.
				httputil.WriteJSON(w, 200, map[string]any{"mode": "execute", "operationId": saved.ID})
				return
			}
			// Both completion paths check the immutable report and selected artifacts.
			if input.Mode == "begin" && saved.Intent == intent &&
				(scope.Action == "force_finish" || scope.Action == "complete" && saved.State == "unknown") {
				httputil.WriteJSON(w, 200, map[string]any{"mode": "execute", "operationId": saved.ID})
				return
			}
			authoritativeTask, _ := authority["task"].(taskResource)
			// The Leader can inspect the task after an uncertain write. This
			// admission neither issues an execution token nor clears the ledger.
			// A still-running execution operation keeps its original fence.
			if input.Mode == "admit" && scope.Action == "get" && saved.TaskKey == scope.TaskKey &&
				authpkg.CallerFromContext(r.Context()).Role == authpkg.RoleTeamLeader &&
				(authoritativeTask.Kind == "main" || authoritativeTask.Kind == "execution" && saved.State == "unknown" && saved.TaskID == scope.TaskID) {
				httputil.WriteJSON(w, 200, map[string]any{"mode": "admitted"})
				return
			}
			// PlanTask commits the plan and every node in one conditional write
			// before dispatch. A first plan whose finish never arrived is exactly as
			// uncertain as a finished-but-unverified one, so both reopen once the
			// authoritative task proves no plan was applied.
			// A "started" plan may still be applying right now: reopening it on a
			// concurrent begin would dispatch the same plan twice. Only an explicit
			// "unknown" (finish never acknowledged) may be reopened after the
			// authoritative Task proves nothing was applied.
			retryPlan := saved.State == "unknown" && saved.Action == "plan" &&
				saved.TaskKey == scope.TaskKey && saved.TaskID == scope.TaskID &&
				authpkg.CallerFromContext(r.Context()).Role == authpkg.RoleTeamLeader &&
				input.Mode == "begin" && scope.Action == "plan"
			if retryPlan {
				// Task documents live in the state backend (service rows on cutover
				// stacks; the OSS object never exists there), so verify through the
				// backend seam instead of reading OSS directly.
				raw, _, rerr := h.taskState.ReadTask(r.Context(), saved.TaskKey)
				var task map[string]any
				if rerr != nil || json.Unmarshal(raw, &task) != nil {
					writeError(w, 503, "Task plan authority unavailable")
					return
				}
				nodes, valid := task["tasks"].([]any)
				retryPlan = task["task_id"] == saved.TaskID && task["task_kind"] == "main" &&
					task["status"] == "planned" && task["task_plan"] == nil &&
					(task["tasks"] == nil || valid && len(nodes) == 0)
			}
			// A rejected file selection can be corrected before a final report
			// exists. The main task CAS still permits only one immutable report.
			retryForceFinish := input.Mode == "begin" && scope.Action == "force_finish" &&
				saved.Action == "force_finish" && saved.State == "unknown" && authoritativeTask.CompletionID == "" &&
				authoritativeTask.Status != "completed" && authoritativeTask.Status != "cancelled"
			// Legacy spec-only main amendments are rejected before mutation.
			rejectedAmend := saved.State == "unknown" && saved.Action == "amend" && saved.CorrectionID == "" &&
				saved.TaskKey == scope.TaskKey && saved.TaskID == scope.TaskID &&
				authoritativeTask.Kind == "main"
			// Older clients recorded an invalid accept as uncertain. The same
			// immutable non-success candidate proves it could not have committed.
			rejectedAccept := saved.State == "unknown" && saved.Action == "accept" &&
				saved.TaskKey == scope.TaskKey && saved.TaskID == scope.TaskID &&
				authoritativeTask.Kind == "execution" && authoritativeTask.Status == "submitted" && authoritativeTask.Review == nil &&
				saved.SubmissionID != "" && saved.SubmissionID == authoritativeTask.SubmissionID &&
				authoritativeTask.ResultStatus != "" && !taskReviewCanAcceptResult(authoritativeTask.ResultStatus) &&
				(input.Mode == "admit" && scope.Action == "get" ||
					input.Mode == "begin" && scope.Action == "reject" && scope.SubmissionID == saved.SubmissionID)
			// Older clients attempted acceptance before approval. The candidate
			// is still submitted and has no committed decision. The final review
			// CAS checks both the current submission and actual human approval.
			retryGatedReview := saved.State == "unknown" && saved.Action == "accept" && saved.TaskKey == scope.TaskKey && saved.TaskID == scope.TaskID &&
				saved.Generation == scope.Generation && saved.SubmissionID != "" && saved.SubmissionID == authoritativeTask.SubmissionID &&
				authoritativeTask.Kind == "execution" && authoritativeTask.Status == "submitted" && authoritativeTask.Review == nil &&
				authoritativeTask.HumanApproval != "" && authpkg.CallerFromContext(r.Context()).Role == authpkg.RoleTeamLeader &&
				(input.Mode == "admit" && scope.Action == "get" || input.Mode == "begin" && scope.SubmissionID == saved.SubmissionID &&
					(scope.Action == "reject" || scope.Action == "accept" && authoritativeTask.HumanApproval == "approved"))
			// Only re-prepare inputs. A failed first publication can be left
			// behind by an amended assignment in a newer generation. Never
			// replay the upload or discard an unresolved execution checkpoint.
			retryBegin := saved.State == "unknown" && input.Mode == "begin" && scope.Action == "begin" &&
				saved.TaskKey == scope.TaskKey && saved.TaskID == scope.TaskID && saved.Generation > 0 &&
				authoritativeTask.Kind == "execution" && authoritativeTask.AssignmentID != "" && authoritativeTask.SubmissionID == ""
			if retryBegin {
				switch saved.Action {
				case "begin":
					retryBegin = saved.Generation <= scope.Generation && authoritativeTask.Status == "assigned" &&
						saved.Intent == canonicalNativeHash([]any{input.Arguments, input.ContentFingerprints, saved.Generation})
				case "files_put":
					retryBegin = saved.Generation < scope.Generation && authoritativeTask.Status == "in_progress"
				default:
					retryBegin = false
				}
			}
			if retryBegin {
				raw, err := h.oss.GetObject(r.Context(), scope.TaskKey)
				var task map[string]json.RawMessage
				if err != nil || json.Unmarshal(raw, &task) != nil {
					writeError(w, 503, "task unavailable")
					return
				}
				execution, ok := h.ownedTaskExecution(w, r, task, false)
				if !ok {
					return
				}
				status, _ := recordStringField(task, "status")
				retryBegin = status == authoritativeTask.Status && execution.Generation == scope.Generation && !unresolvedOperation(execution.Checkpoint)
				if saved.Action == "files_put" {
					amendment, _ := recordStringField(task, "amend_notification")
					retryBegin = retryBegin && amendment != "" && task["task_files"] == nil && task["task_submission"] == nil
				} else {
					retryBegin = retryBegin && (execution.Checkpoint == nil || execution.Checkpoint.Result == nil)
				}
			}
			sameGenerationSubmission := saved.Generation == scope.Generation &&
				(input.Mode == "admit" && scope.Action == "get" ||
					input.Mode == "begin" && (scope.Action == "begin" || scope.Action == "submit"))
			// A recovered Worker can report a blocker without resolving or
			// replaying an earlier tool. A submission cannot notify anyone
			// before its conditional Task record commit.
			recoveredBlocker := saved.Generation < scope.Generation && input.Mode == "begin" &&
				scope.Action == "submit" && coordinationString(input.Arguments, "status") == "BLOCKED" &&
				authoritativeTask.AssignmentID != ""
			retrySubmit := saved.State == "unknown" && saved.Action == "submit" &&
				saved.TaskKey == scope.TaskKey && saved.TaskID == scope.TaskID &&
				authoritativeTask.Kind == "execution" && authoritativeTask.Status == "in_progress" &&
				authoritativeTask.SubmissionID == "" && (sameGenerationSubmission || recoveredBlocker)
			if retrySubmit && recoveredBlocker {
				raw, err := h.oss.GetObject(r.Context(), scope.TaskKey)
				var task map[string]json.RawMessage
				if err != nil || json.Unmarshal(raw, &task) != nil {
					writeError(w, 503, "Task execution authority unavailable")
					return
				}
				execution, ok := h.ownedTaskExecution(w, r, task, true)
				if !ok {
					return
				}
				if execution.Generation != scope.Generation {
					writeError(w, 409, "task execution changed")
					return
				}
			}
			retryCorrection := input.Mode == "begin" && saved.State == "unknown" && saved.Action == scope.Action &&
				saved.TaskKey == scope.TaskKey && saved.TaskID == scope.TaskID && saved.Team == scope.Team &&
				authpkg.CallerFromContext(r.Context()).Role == authpkg.RoleTeamLeader &&
				h.retireUncommittedChange(r, store, saved, scope, authoritativeTask.ID, input.Arguments)
			// A begin whose finish never arrived is provable from the authoritative
			// Task: status in_progress on the same Task means the begin effect
			// committed, so the worker may resume instead of replaying the CLI. A
			// status still assigned/planned proves the uncertain begin never
			// committed; reopen that ledger slot so the worker can retry after
			// recovery instead of being fenced out for the rest of the generation.
			retryAuthoritativeBegin := false
			var beginResult map[string]any
			if saved.State == "unknown" && saved.Action == "begin" &&
				saved.TaskKey == scope.TaskKey && saved.TaskID == scope.TaskID &&
				(authpkg.CallerFromContext(r.Context()).Role == authpkg.RoleWorker || authpkg.CallerFromContext(r.Context()).Role == authpkg.RoleTeamLeader) {
				if task, ok := authority["task"].(taskResource); ok && task.ID == saved.TaskID {
					if task.Status == "in_progress" && saved.Generation == scope.Generation {
						retryAuthoritativeBegin = true
						beginResult = map[string]any{"ok": true, "task": task}
					} else if task.Status == "assigned" || task.Status == "planned" {
						retryAuthoritativeBegin = true
					}
				}
			}
			// A review_missing rejection happens before the review/accept effect,
			// so an uncertain accept on a still-submitted Task is provably
			// unapplied. Reopen it after the reviewer records the missing review;
			// otherwise the first review_missing 409 fenced the Leader out of every
			// later accept of the same candidate.
			retryAuthoritativeAccept := false
			if saved.State == "unknown" && saved.Action == "accept" &&
				saved.TaskKey == scope.TaskKey && saved.TaskID == scope.TaskID &&
				authpkg.CallerFromContext(r.Context()).Role == authpkg.RoleTeamLeader {
				if task, ok := authority["task"].(taskResource); ok && task.ID == saved.TaskID && task.Status == "submitted" && task.ResultStatus == "" {
					retryAuthoritativeAccept = true
				}
			}
			if retryAuthoritativeBegin || retryAuthoritativeAccept {
				saved.State, saved.Result = "verified", beginResult
				encoded, _ := json.Marshal(saved)
				if err := store.PutObjectIfMatchStrict(r.Context(), key, encoded, contentETag(data)); err != nil {
					writeError(w, http.StatusServiceUnavailable, "native operation ledger unavailable")
					return
				}
				// The ledger was rewritten above; bind the next conditional write to
				// the version this response just produced instead of the stale read
				// ETag that would fail the reopened operation with a 409.
				data = encoded
				if retryAuthoritativeBegin {
					// Only a begin proven committed by the authoritative Task may be
					// answered with a receipt: the harness treats mode=recovered as
					// usable only when the result confirms the requested effect. An
					// unapplied begin reopens the slot so the incoming operation
					// executes (mode=execute) instead of returning a nil receipt.
					if beginResult != nil && input.Mode == "begin" && (scope.Action == "begin" || scope.Action == "get") {
						httputil.WriteJSON(w, 200, map[string]any{"mode": "recovered", "operationId": saved.ID, "result": beginResult})
						return
					}
					// Begin took effect, or never did: let the incoming operation start
					// a fresh slot rather than replaying a possibly side-effecting run.
					saved.Intent, saved.Result = "", nil
				} else {
					saved.Intent = ""
				}
			}
			// Symmetric to reopening a provably-unapplied slot: when the
			// authoritative Task proves the uncertain mutation already committed,
			// close the fence instead of answering mode=verify forever. The R1
			// gateway writes through the service row, so the authoritative receipt
			// is the service task view; the canonical Harness confirms that view.
			fenceClosed := false
			if !retryAuthoritativeBegin && !retryAuthoritativeAccept && !retrySubmit && saved.State == "unknown" && saved.Generation == scope.Generation &&
				saved.TaskKey == scope.TaskKey && saved.TaskID == scope.TaskID {
				receipt := canonicalAppliedReceipt(saved.Action, saved.SubmissionID, authoritativeTask)
				if receipt != nil && (saved.Action != "submit" || saved.Generation == scope.Generation) {
					saved.State, saved.Result = "verified", receipt
					encoded, _ := json.Marshal(saved)
					if err := store.PutObjectIfMatchStrict(r.Context(), key, encoded, contentETag(data)); err != nil {
						writeError(w, http.StatusServiceUnavailable, "native operation ledger unavailable")
						return
					}
					data = encoded
					fenceClosed = true
				}
			}
			if !retryCorrection && !retryForceFinish && !retryPlan && !rejectedAmend && !rejectedAccept && !retryGatedReview && !retryBegin && !retrySubmit && !retryAuthoritativeBegin && !retryAuthoritativeAccept && !fenceClosed {

				httputil.WriteJSON(w, 200, map[string]any{"mode": "verify", "operationId": saved.ID, "authority": authority})
				return
			}
		}
		if input.Mode == "admit" {
			if saved.Generation != scope.Generation || (saved.Action == "complete" && saved.CompletionRound != scope.CompletionRound) {
				saved.Result = nil
			}
			httputil.WriteJSON(w, 200, map[string]any{"mode": "admitted", "result": saved.Result, "action": saved.Action, "sourceEventId": saved.SourceEventID, "submissionId": saved.SubmissionID})
			return
		}
		if !absent && saved.Intent == intent && saved.Result != nil {
			httputil.WriteJSON(w, 200, map[string]any{"mode": "recovered", "operationId": saved.ID, "result": saved.Result})
			return
		}
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			writeError(w, 503, "native operation identity unavailable")
			return
		}
		scope.ID, scope.Intent, scope.State = hex.EncodeToString(id[:]), intent, "started"
		next, _ := json.Marshal(scope)
		if absent {
			err = store.PutObjectIfNoneMatchStrict(r.Context(), key, next)
		} else {
			err = store.PutObjectIfMatchStrict(r.Context(), key, next, contentETag(data))
		}
		if err != nil {
			writeError(w, 409, "native operation changed; reread before execution")
			return
		}
		httputil.WriteJSON(w, 200, map[string]any{"mode": "execute", "operationId": scope.ID})
		return
	}
	// Verify the original acknowledgement after a restart without reusing its
	// native preparation paths. Other unknown mutations keep their replay fence.
	if input.Mode == "finish" && saved.Action == "begin" && scope.Action == "begin" {
		intent = canonicalNativeHash([]any{input.Arguments, input.ContentFingerprints, saved.Generation})
	}
	if absent || input.OperationID != saved.ID || intent != saved.Intent {
		writeError(w, 409, "native operation ownership changed")
		return
	}
	if input.Mode == "unknown" {
		// A lost finish response must not discard a receipt already durably saved.
		if saved.State != "verified" {
			saved.State = "unknown"
		}
	} else if input.Result["outcome"] == "input_changed" {
		if !h.nativeInputRefreshReceipt(w, r, saved, input, scope.sourceActor) {
			return
		}
		saved.State, saved.Result = "verified", input.Result
	} else {
		// The legacy controller receipt wraps the task envelope as result.task;
		// under the R1 cutover the CLI result is the flat service task view. The
		// same authoritative identity is read from either spelling.
		task := canonicalResultTask(input.Result)
		if input.Result == nil || input.Result["ok"] == false {
			writeError(w, 409, "verified canonical receipt required")
			return
		}
		authority, err := h.nativeOperationAuthority(r, saved)
		if err != nil {
			writeError(w, 503, "Task receipt authority unavailable")
			return
		}
		encoded, _ := json.Marshal(authority["task"])
		var actual map[string]any
		_ = json.Unmarshal(encoded, &actual)
		if actual == nil {
			writeError(w, 409, "Task receipt not durably present")
			return
		}
		if saved.Action == "files_put" {
			raw, err := h.oss.GetObject(r.Context(), saved.TaskKey)
			var record map[string]json.RawMessage
			if err != nil || json.Unmarshal(raw, &record) != nil {
				writeError(w, 503, "artifact authority unavailable")
				return
			}
			files, err := h.taskFileResources(r.Context(), saved.TaskKey, saved.TaskID, record)
			matched := false
			for _, file := range files {
				if file.ArtifactID != "" && file.ArtifactID == coordinationString(input.Result, "artifactId") && file.Version == coordinationString(input.Result, "version") {
					matched = true
				}
			}
			if err != nil || !matched {
				writeError(w, 409, "artifact receipt not durably present")
				return
			}
		} else if saved.Action == "rework" {
			mainID := coordinationString(actual, "id")
			if mainID == "" || saved.ReworkID == "" || task["id"] != mainID || input.Result["reworkedTaskId"] != saved.TaskID ||
				input.Result["reworkId"] != saved.ReworkID || authority["reworkId"] != saved.ReworkID {
				writeError(w, 409, "rework receipt not durably present")
				return
			}
		} else {
			if coordinationString(task, "id") != saved.TaskID {
				writeError(w, 409, "Task receipt identity changed")
				return
			}
			if saved.RenameTitle != "" && (task["title"] != saved.RenameTitle || actual["title"] != saved.RenameTitle) {
				writeError(w, 409, "title receipt mismatch")
				return
			}
			if saved.RevisionID != "" && (coordinationMap(input.Result, "amendment")["id"] != saved.RevisionID || coordinationMap(authority, "amendment")["id"] != saved.RevisionID) {
				writeError(w, 409, "revision receipt not durably present")
				return
			}
			if saved.CorrectionID != "" && (input.Result["correctionId"] != saved.CorrectionID || authority["correctionId"] != saved.CorrectionID) {
				writeError(w, 409, "correction receipt not durably present")
				return
			}
			field := map[string]string{"plan": "planId", "submit": "submissionId", "complete": "completionId", "force_finish": "completionId", "begin": "assignmentId"}[saved.Action]
			if field != "" {
				receiptID, actualID := coordinationString(task, field), coordinationString(actual, field)
				if actualID == "" && saved.Action == "complete" && coordinationString(actual, "status") == "completed" {
					// The R1 service row carries no protocol completionId residual:
					// a completed authoritative main Task is the completion receipt,
					// so the derived canonical receipt identity is accepted here.
				} else if receiptID == "" || receiptID != actualID {
					writeError(w, 409, "canonical receipt identity changed")
					return
				}
			}
			if saved.Action == "accept" || saved.Action == "reject" {
				review := coordinationMap(input.Result, "review")
				current := coordinationMap(actual, "review")
				legacyReceipt := coordinationString(review, "id") != "" &&
					coordinationString(review, "id") == coordinationString(current, "id") &&
					coordinationString(review, "submissionId") == saved.SubmissionID
				switch {
				case legacyReceipt:
					// The durable protocol review residual is the legacy receipt.
				case canonicalServiceDecisionReceipt(saved.Action, saved.SubmissionID, review, actual):
					// The R1 gateway synthesizes review.id
					// "service-<action>:<submission>"; the authoritative decided
					// service row is the proof for that exact candidate.
				case len(review) == 0 && canonicalServiceDecisionApplied(saved.Action, saved.SubmissionID, task, actual):
					// Flat service view without the legacy envelope.
				default:
					writeError(w, 409, "candidate decision authority changed")
					return
				}
			}
			if saved.Action == "force_finish" {
				reason := strings.TrimSpace(coordinationString(input.Arguments, "reason"))
				if actual["status"] != "completed" || actual["resultStatus"] != "SUCCESS" || reason == "" ||
					actual["forceFinishReason"] != reason || task["forceFinishReason"] != reason {
					writeError(w, 409, "forced completion is not durable")
					return
				}
			}
			if saved.Action == "cancel" && coordinationString(actual, "status") != "cancelled" {
				writeError(w, 409, "cancellation is not durable")
				return
			}
			if saved.Action == "create" && coordinationString(actual, "originEventId") != saved.SourceEventID {
				writeError(w, 409, "original source authority changed")
				return
			}
		}
		saved.State, saved.Result = "verified", input.Result
	}
	next, _ := json.Marshal(saved)
	if err := store.PutObjectIfMatchStrict(r.Context(), key, next, contentETag(data)); err != nil {
		writeError(w, 409, "native operation changed; retain verification fence")
		return
	}
	httputil.WriteJSON(w, 200, map[string]any{"mode": saved.State, "operationId": saved.ID})
}

// A successful input refresh is explicit no-effect authority, not a CLI error.
// Reuse the same Matrix frontier reader as CreateTask and verify the returned
// prefix; a concurrently newer message need not invalidate the earlier receipt.
func (h *TaskHandler) nativeInputRefreshReceipt(w http.ResponseWriter, r *http.Request, saved canonicalNativeOperation, input canonicalNativeRequest, sourceActor string) bool {
	if saved.Action != "create" || input.Result["ok"] != true || input.Result["noTaskRegistered"] != true || coordinationString(input.Result, "sourceEventId") != saved.SourceEventID {
		writeError(w, 409, "verified input refresh control result required")
		return false
	}
	if _, err := h.oss.GetObject(r.Context(), saved.TaskKey); !errors.Is(err, os.ErrNotExist) {
		writeError(w, 409, "source Task absence is not verified")
		return false
	}
	source := coordinationMap(input.Arguments, "_nativeSource")
	frontier := coordinationString(source, "frontierEventId")
	if frontier == "" {
		frontier = saved.SourceEventID
	}
	kind := taskSourceKind(authpkg.CallerFromContext(r.Context()))
	updates, status := h.coordination.taskNewerInputsFor(r.Context(), kind, sourceActor, coordinationString(source, "roomId"), coordinationString(source, "userId"), frontier)
	if status != 0 {
		writeError(w, status, "source frontier authority unavailable")
		return false
	}
	returned, ok := input.Result["inputs"].([]any)
	if !ok || len(returned) == 0 || len(returned) > len(updates) {
		writeError(w, 409, "input refresh identities changed")
		return false
	}
	expected, _ := json.Marshal(updates[:len(returned)])
	actual, _ := json.Marshal(returned)
	if !sameJSONValue(expected, actual) {
		writeError(w, 409, "input refresh source content changed")
		return false
	}
	return true
}

// Use the plan's own conditional write to order a replacement against a
// delayed CLI call. Either its receipt wins, or its change ID is retired
// before we replace the ledger entry. A failed ledger CAS is safe to retry.
func (h *TaskHandler) retireUncommittedChange(r *http.Request, store conditionalWriter, saved, next canonicalNativeOperation, mainID string, args map[string]any) bool {
	if !isSafeTaskID(mainID) || strings.TrimSpace(coordinationString(args, "spec")) == "" || strings.TrimSpace(coordinationString(args, "note")) == "" {
		return false
	}
	oldID, newID := saved.CorrectionID, next.CorrectionID
	key := saved.TaskKey
	switch saved.Action {
	case "amend":
		if mainID != saved.TaskID {
			return false
		}
	case "rework":
		oldID, newID = saved.ReworkID, next.ReworkID
		key = path.Join(path.Dir(path.Dir(key)), mainID, "meta.json")
	default:
		return false
	}
	if !validArtifactDigest(oldID) || !validArtifactDigest(newID) || oldID == newID {
		return false
	}
	main, _, _, body, err := h.readTaskPlan(r.Context(), key, "")
	if err != nil || main["task_id"] != mainID || main["team_id"] != saved.Team || main["task_deleting"] == true || main["status"] != "in_progress" {
		return false
	}
	if saved.Action == "amend" {
		if _, exists := main["task_plan_amendments"]; exists && coordinationMap(main, "task_plan_amendments") == nil {
			return false
		}
		if coordinationMap(main, "task_plan_amendments")[oldID] != nil || main["task_correction_id"] == oldID {
			return false
		}
	} else {
		if _, exists := main["task_attempts"]; exists && coordinationMap(main, "task_attempts") == nil {
			return false
		}
		if coordinationMap(main, "task_attempts")[saved.TaskID] != nil || main["task_rework_id"] == oldID {
			return false
		}
	}
	// Keep all unrelated fields, including large numeric values, intact.
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return false
	}
	retired := map[string]string{}
	if raw, exists := fields["task_superseded_changes"]; exists && (json.Unmarshal(raw, &retired) != nil || retired == nil) {
		return false
	}
	if retired[newID] != "" {
		return false
	}
	if retired[oldID] != "" {
		return true
	}
	retired[oldID] = newID
	fields["task_superseded_changes"], err = json.Marshal(retired)
	if err != nil {
		return false
	}
	data, err := json.Marshal(fields)
	return err == nil && len(data) <= taskMetaCommitMaxBytes && store.PutObjectIfMatchStrict(r.Context(), key, data, contentETag(body)) == nil
}

func rejectSupersededChange(w http.ResponseWriter, main map[string]any, id string) bool {
	if coordinationMap(main, "task_superseded_changes")[id] == nil {
		return false
	}
	httputil.WriteJSON(w, http.StatusConflict, map[string]any{"ok": false, "effect": "none", "error": "invalid_task_target", "message": "This request was superseded. Read the current plan instead of replaying it."})
	return true
}

// canonicalResultTask normalizes one canonical Tool receipt task. The legacy
// controller receipt wraps it as result.task (camelCase taskResource); under the
// R1 cutover the CLI returns the flat service task view (snake_case). Callers
// must not depend on which backend produced the receipt.
func canonicalResultTask(result map[string]any) map[string]any {
	if task := coordinationMap(result, "task"); len(task) > 0 {
		return task
	}
	id := coordinationString(result, "id")
	if id == "" {
		return nil
	}
	first := func(keys ...string) string {
		for _, key := range keys {
			if value := coordinationString(result, key); value != "" {
				return value
			}
		}
		return ""
	}
	return map[string]any{
		"id":           id,
		"status":       coordinationString(result, "status"),
		"kind":         first("kind", "task_kind"),
		"submissionId": first("submissionId", "submission_id"),
		"completionId": first("completionId", "completion_id"),
		"mainTaskId":   first("mainTaskId", "main_task_id"),
	}
}

// canonicalServiceTaskView is the receipt the controller returns from the
// authoritative R1 task row when a canonical mutation's effect is proven
// applied. It carries only identities the row actually holds.
func canonicalServiceTaskView(task taskResource) map[string]any {
	view := map[string]any{"id": task.ID, "status": task.Status}
	for key, value := range map[string]string{
		"kind": task.Kind, "submissionId": task.SubmissionID, "mainTaskId": task.MainTaskID,
	} {
		if value != "" {
			view[key] = value
		}
	}
	return map[string]any{"ok": true, "task": view}
}

// canonicalAppliedReceipt returns a durable receipt when the authoritative Task
// proves the uncertain mutation already committed. It is the symmetric half of
// the retryBegin/retryAccept reopening: without it an applied-but-unconfirmed
// canonical call stays fenced forever and later admissions answer mode=verify
// even though the effect is visible on the Task.
func canonicalAppliedReceipt(action, submission string, task taskResource) map[string]any {
	if task.ID == "" || task.Status == "" {
		return nil
	}
	matchesCandidate := submission == "" || task.SubmissionID == submission
	switch action {
	case "submit":
		if (task.Status == "submitted" || task.Status == "completed") && task.SubmissionID != "" {
			return canonicalServiceTaskView(task)
		}
	case "accept":
		if task.Status == "completed" && task.SubmissionID != "" && matchesCandidate {
			return canonicalServiceTaskView(task)
		}
	case "reject":
		if (task.Status == "revision" || task.Status == "blocked") && task.SubmissionID != "" && matchesCandidate {
			return canonicalServiceTaskView(task)
		}
	case "complete":
		if task.Status == "completed" {
			return canonicalServiceTaskView(task)
		}
	case "cancel":
		if task.Status == "cancelled" {
			return canonicalServiceTaskView(task)
		}
	}
	return nil
}

// canonicalServiceDecisionApplied is the R1 receipt proof for accept/reject:
// the authoritative service row shows the decision on the same candidate even
// though the protocol review residual is not reconstructed there. Unknown or
// mismatched identities keep the fence (fail closed).

// canonicalServiceDecisionReceipt recognizes the controller-synthesized R1
// decision receipt. The R1 gateway replies with the legacy envelope but the
// service row carries no protocol review residual, so review.id is the
// synthesized identity "service-<action>:<submission>". Accept it only for the
// exact candidate, only with the matching decision/status, and only when the
// authoritative task view shows the decided state (candidate matching is never
// weakened).
func canonicalServiceDecisionReceipt(action, submission string, review, actual map[string]any) bool {
	if len(review) == 0 || submission == "" || (action != "accept" && action != "reject") {
		return false
	}
	if coordinationString(review, "id") != "service-"+action+":"+submission ||
		coordinationString(review, "submissionId") != submission {
		return false
	}
	accepted, _ := review["accepted"].(bool)
	if accepted != (action == "accept") {
		return false
	}
	actualSubmission := coordinationString(actual, "submissionId")
	if actualSubmission == "" {
		actualSubmission = coordinationString(actual, "submission_id")
	}
	if actualSubmission != submission {
		return false
	}
	status := coordinationString(actual, "status")
	if coordinationString(review, "status") != status {
		return false
	}
	if action == "accept" {
		return status == "completed"
	}
	return status == "revision" || status == "blocked"
}

func canonicalServiceDecisionApplied(action, submission string, receipt, actual map[string]any) bool {
	if submission == "" {
		return false
	}
	for _, view := range []map[string]any{receipt, actual} {
		candidate := coordinationString(view, "submissionId")
		if candidate == "" {
			candidate = coordinationString(view, "submission_id")
		}
		if candidate != submission {
			return false
		}
	}
	switch action {
	case "accept":
		return coordinationString(actual, "status") == "completed"
	case "reject":
		status := coordinationString(actual, "status")
		return status == "revision" || status == "blocked"
	}
	return false
}
