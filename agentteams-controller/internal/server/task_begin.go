package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

type taskInputContext struct {
	TaskID       string             `json:"taskId"`
	SubmissionID string             `json:"submissionId,omitempty"`
	Summary      string             `json:"summary,omitempty"`
	Purpose      string             `json:"purpose,omitempty"`
	Review       *taskReview        `json:"review,omitempty"`
	ReadOnly     bool               `json:"readOnly"`
	Files        []taskFileResource `json:"files"`
}

// Public recovery context excludes storage keys and Matrix delivery credentials.
type taskResumeContext struct {
	Version        uint64         `json:"version"`
	CompletedSteps []string       `json:"completedSteps"`
	RemainingSteps []string       `json:"remainingSteps"`
	Operation      *taskOperation `json:"operation,omitempty"`
}

// An owner may prepare or submit a report without settling a native tool effect.
func (h *ProjectHandler) ownedTaskExecution(w http.ResponseWriter, r *http.Request, task map[string]json.RawMessage, reporting bool) (taskExecution, bool) {
	caller := authpkg.CallerFromContext(r.Context())
	var execution taskExecution
	if !recoveryCaller(caller) || h.recovery == nil || !h.recovery.owns(r.Context(), caller, task) {
		writeError(w, 403, "task is not assigned to you")
		return execution, false
	}
	if caller.ServiceAccountNamespace != "" && caller.ServiceAccountNamespace != h.recovery.deps.Namespace {
		writeError(w, 403, "task execution namespace changed")
		return execution, false
	}
	if json.Unmarshal(task["execution"], &execution) != nil || execution.Generation == 0 || (execution.State != "active" && !(reporting && execution.State == "needs_verification")) || execution.ProcessID == "" || execution.ProcessID != r.Header.Get("X-AgentTeams-Process-ID") {
		writeError(w, 409, "task execution changed")
		return execution, false
	}
	instance, _, err := h.recovery.resolveInstance(r.Context(), caller, nil)
	if err != nil {
		writeError(w, 503, "execution identity unavailable")
		return execution, false
	}
	if instance != execution.InstanceID {
		writeError(w, 409, "task execution instance changed")
		return execution, false
	}
	return execution, true
}

// Give the submitter only the work this delivery could unlock. This snapshot
// is writing guidance, never a routing or authorization decision.
func nextTaskTitles(nodes []projectTaskMeta, current string) []string {
	ready := map[string]bool{current: true}
	for _, node := range nodes {
		if node.Status == "completed" {
			ready[node.TaskID] = true
		}
	}
	var titles []string
	for _, node := range nodes {
		if node.Status != "planned" || node.Title == "" || !slices.Contains(node.DependsOn, current) {
			continue
		}
		if !slices.ContainsFunc(node.DependsOn, func(id string) bool { return !ready[id] }) {
			titles = append(titles, node.Title)
		}
	}
	return titles
}

// taskBeginInputs reads accepted prerequisites and the exact rejected revision
// base from this main task. It never searches other teams or infers a Project.
func (h *ProjectHandler) taskBeginInputs(r *http.Request, key string, task map[string]any, spec *string) ([]taskInputContext, []string, error) {
	inputs := []taskInputContext{}
	mainID := coordinationString(task, "main_task_id")
	if mainID == "" {
		return inputs, nil, nil
	}
	if !isSafeTaskID(mainID) {
		return nil, nil, errors.New("invalid main task identity")
	}
	mainKey := path.Join(path.Dir(path.Dir(key)), mainID, "meta.json")
	body, _, err := h.taskState.ReadTask(r.Context(), mainKey)
	var main struct {
		ID       string                      `json:"task_id"`
		Kind     string                      `json:"task_kind"`
		Status   string                      `json:"status"`
		Tasks    []projectTaskMeta           `json:"tasks"`
		RoomID   string                      `json:"room_id"`
		Attempts map[string]taskBeginAttempt `json:"task_attempts"`
	}
	if err != nil || json.Unmarshal(body, &main) != nil {
		return nil, nil, errors.New("main task unavailable")
	}
	if main.ID != mainID || main.Kind != "main" || (main.Status != "assigned" && main.Status != "in_progress") {
		return nil, nil, errors.New("main task is not active")
	}
	var node *projectTaskMeta
	for i := range main.Tasks {
		if main.Tasks[i].TaskID == coordinationString(task, "task_id") {
			node = &main.Tasks[i]
			break
		}
	}
	if node == nil || node.AssignedTo != coordinationString(task, "assigned_to") {
		return nil, nil, errors.New("assignment does not match the main task")
	}
	if prefix := mainInputPrefix(body, candidateTeam(mainKey), mainID); prefix != "" {
		files, err := h.mainInputFiles(r.Context(), prefix)
		if err != nil {
			return nil, nil, err
		}
		if len(files) != 0 {
			inputs = append(inputs, taskInputContext{TaskID: mainID, Purpose: "mainInput", ReadOnly: true, Files: files})
		}
	}
	for _, dependency := range node.DependsOn {
		if !isSafeTaskID(dependency) {
			return nil, nil, errors.New("invalid prerequisite identity")
		}
		accepted := false
		for _, candidate := range main.Tasks {
			if candidate.TaskID == dependency && candidate.Status == "completed" {
				accepted = true
				break
			}
		}
		if !accepted {
			return nil, nil, fmt.Errorf("prerequisite %s is not accepted in the main task", dependency)
		}
		upstreamKey := path.Join(path.Dir(path.Dir(key)), dependency, "meta.json")
		body, _, err := h.taskState.ReadTask(r.Context(), upstreamKey)
		var upstream map[string]any
		var raw map[string]json.RawMessage
		if err != nil || json.Unmarshal(body, &upstream) != nil || json.Unmarshal(body, &raw) != nil {
			return nil, nil, fmt.Errorf("prerequisite %s unavailable", dependency)
		}
		if coordinationString(upstream, "task_id") != dependency || coordinationString(upstream, "main_task_id") != mainID || coordinationString(upstream, "project_id") != coordinationString(task, "project_id") || coordinationString(upstream, "status") != "completed" {
			return nil, nil, fmt.Errorf("prerequisite %s is not accepted", dependency)
		}
		files, err := h.acceptedTaskFileResources(r, upstreamKey, dependency, raw)
		if err != nil {
			return nil, nil, fmt.Errorf("prerequisite %s files unavailable: %w", dependency, err)
		}
		inputs = append(inputs, taskInputContext{TaskID: dependency, SubmissionID: coordinationString(upstream, "submission_id"), Summary: coordinationString(upstream, "summary"), ReadOnly: true, Files: files})
	}
	if previous := coordinationString(task, "revision_of"); previous != "" {
		attempt, exists := main.Attempts[previous]
		if !isSafeTaskID(previous) || previous == node.TaskID || node.RevisionOf != previous || !exists || attempt.TaskID != previous || (attempt.Status != "revision" && attempt.Status != "blocked") || attempt.ReviewID == "" {
			return nil, nil, errors.New("revision base does not match the main task's rejected attempt")
		}
		body, err := h.oss.GetObject(r.Context(), path.Join(path.Dir(path.Dir(key)), previous, "meta.json"))
		var base map[string]any
		if err != nil || json.Unmarshal(body, &base) != nil || coordinationString(base, "task_id") != previous || coordinationString(base, "task_kind") != "execution" || coordinationString(base, "main_task_id") != mainID || coordinationString(base, "project_id") != coordinationString(task, "project_id") || coordinationString(base, "status") != attempt.Status {
			return nil, nil, errors.New("rejected revision base unavailable in this task scope")
		}
		// Structural amendments retire unfinished assignments without a submission.
		// Authenticate the amendment and its assignee; there is no candidate to import.
		if attempt.SubmissionID == "" {
			if !matchesAmendedAssignment(base, task, main.RoomID, *node, attempt) {
				return nil, nil, errors.New("assignment does not match the archived structural amendment")
			}
		} else {
			var review taskReview
			encoded, _ := json.Marshal(base["task_review"])
			candidate := publicTaskCandidate(base)
			if json.Unmarshal(encoded, &review) != nil || review.ID != attempt.ReviewID || review.Accepted || review.Status != attempt.Status || review.ReplacementSpec == "" || review.SubmissionID != attempt.SubmissionID || candidate == nil || candidate.ID != review.SubmissionID {
				return nil, nil, errors.New("rejected revision candidate or review identity changed")
			}
			if review.ResumeVersion != "" {
				found := false
				for _, input := range inputs {
					if input.Purpose == "mainInput" && readyInputVersion(input.Files, review.ResumeInput) == review.ResumeVersion {
						found = true
					}
				}
				if !found {
					return nil, nil, errors.New("resumed main input missing or changed")
				}
			}
			inputs = append(inputs, taskInputContext{TaskID: previous, SubmissionID: candidate.ID, Summary: candidate.Summary, Purpose: "revisionBase", Review: &review, ReadOnly: true, Files: candidate.Artifacts})
		}
	}
	if spec != nil && main.RoomID != "" && main.RoomID == coordinationString(task, "room_id") {
		caller := authpkg.CallerFromContext(r.Context())
		worker := caller.WorkerName
		if worker == "" {
			worker = caller.Username
		}
		text, err := revisionSupplements(r.Context(), h.oss, worker, candidateTeam(key), main.RoomID, *node, main.Attempts)
		if err != nil {
			return nil, nil, errors.New("confirmed task supplements unavailable")
		}
		if text != "" {
			*spec += "\n\n# Confirmed user supplements for this step\n" + text
		}
	}
	return inputs, nextTaskTitles(main.Tasks, node.TaskID), nil
}

// BeginTask acknowledges a registered execution and returns its complete public
// context. Native execution claiming remains owned by the existing recovery API.
func (h *ProjectHandler) BeginTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isSafeTaskID(id) {
		writeError(w, 400, "invalid task id")
		return
	}
	key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
	if !ok {
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		current, currentVersion, err := h.taskState.ReadTask(r.Context(), key)
		var task map[string]any
		var raw map[string]json.RawMessage
		if err != nil || json.Unmarshal(current, &task) != nil || json.Unmarshal(current, &raw) != nil {
			writeError(w, 503, "task snapshot unavailable")
			return
		}
		status := coordinationString(task, "status")
		if coordinationString(task, "task_id") != id || coordinationString(task, "task_kind") == "main" || (status != "assigned" && status != "in_progress") {
			writeError(w, 409, "task is not an assigned execution")
			return
		}
		// Controller-planned executions that acknowledged through the shared-meta
		// path may reach begin without an execution block. Establish the block
		// from the caller's native process/instance so submit can prove ownership.
		var existingExecution taskExecution
		if len(raw["execution"]) > 0 {
			if err := json.Unmarshal(raw["execution"], &existingExecution); err != nil {
				writeError(w, 503, "task execution metadata unavailable")
				return
			}
		}
		if existingExecution.Generation == 0 {
			caller := authpkg.CallerFromContext(r.Context())
			process := r.Header.Get("X-AgentTeams-Process-ID")
			if process != "" && h.recovery != nil && recoveryCaller(caller) {
				instance, runtime, ierr := h.recovery.resolveInstance(r.Context(), caller, nil)
				if ierr != nil || instance == "" {
					writeError(w, 503, "execution identity unavailable")
					return
				}
				execution := taskExecution{Generation: 1, InstanceID: instance, ProcessID: process, Runtime: runtime, State: "active"}
				task["execution"] = execution
				encodedExecution, jerr := json.Marshal(execution)
				if jerr != nil {
					writeError(w, 503, "execution block unavailable")
					return
				}
				raw["execution"] = encodedExecution
				next, jerr := json.Marshal(task)
				if jerr != nil {
					writeError(w, 503, "execution block unavailable")
					return
				}
				newVersion, cerr := h.taskState.CommitTaskMeta(r.Context(), key, next, currentVersion)
				if cerr != nil {
					if errors.Is(cerr, ErrTaskVersionConflict) {
						continue
					}
					writeError(w, 503, "execution block commit needs retry")
					return
				}
				current, currentVersion = next, newVersion
			}
		}
		if !h.taskExecutionAdmission(w, r, key, task) {
			return
		}
		execution, ok := h.ownedTaskExecution(w, r, raw, status == "in_progress")
		if !ok {
			return
		}
		if cp := execution.Checkpoint; cp != nil && cp.Result != nil && cp.Delivery != "delivered" {
			writeError(w, 409, "saved task result requires delivery recovery, not new business execution")
			return
		}
		spec := coordinationString(task, "spec")
		if strings.TrimSpace(spec) == "" {
			body, err := h.taskState.ReadBlob(r.Context(), path.Dir(key)+"/spec.md")
			if err != nil || strings.TrimSpace(string(body)) == "" {
				writeError(w, 503, "task specification unavailable")
				return
			}
			spec = string(body)
		}
		inputs, nextTitles, err := h.taskBeginInputs(r, key, task, &spec)
		if err != nil {
			writeError(w, 409, err.Error())
			return
		}
		if status == "assigned" {
			task["status"] = "in_progress"
			appendTaskOperationHistory(task, "assigned", "in_progress", "ack_task", authzActor(authpkg.CallerFromContext(r.Context())))
			next, err := json.Marshal(task)
			if err == nil {
				_, err = h.taskState.CommitTaskMeta(r.Context(), key, next, currentVersion)
			}
			if err != nil {
				if errors.Is(err, ErrTaskVersionConflict) {
					continue
				}
				writeError(w, 503, "task acknowledgement unavailable")
				return
			}
			current = next
		}
		if execution.State == "active" {
			if err := h.advanceMainTaskExecution(r.Context(), key, current); err != nil {
				writeError(w, 503, "task acknowledged; main phase update needs retry")
				return
			}
		}
		view := publicTaskResource(id, team, task)
		view.Spec = spec
		version := contentETag(current)
		var checkpoint *taskResumeContext
		if cp := execution.Checkpoint; cp != nil {
			checkpoint = &taskResumeContext{cp.Version, cp.CompletedSteps, cp.RemainingSteps, cp.Operation}
			if cp.Operation != nil {
				operation := *cp.Operation
				for _, artifact := range cp.Artifacts {
					if operation.Evidence == artifact.Key {
						operation.Evidence = "Native tool results are saved; your framework restores this evidence."
						break
					}
				}
				checkpoint.Operation = &operation
			}
		}
		w.Header().Set("ETag", version)
		httputil.WriteJSON(w, 200, struct {
			Version        string             `json:"version"`
			Task           taskResource       `json:"task"`
			Inputs         []taskInputContext `json:"inputs"`
			NextTaskTitles []string           `json:"nextTaskTitles,omitempty"`
			Generation     uint64             `json:"generation"`
			Checkpoint     *taskResumeContext `json:"checkpoint,omitempty"`
		}{version, view, inputs, nextTitles, execution.Generation, checkpoint})
		return
	}
	writeError(w, 409, "task changed during acknowledgement; retry begin")
}

// New submissions freeze output identities. Catalog heads also include published
// intermediates and may reference a different version, so never use them as the
// accepted dependency snapshot. Legacy tasks retain their declared-output view.
func (h *ProjectHandler) acceptedTaskFileResources(r *http.Request, key, id string, raw map[string]json.RawMessage, selected ...string) ([]taskFileResource, error) {
	if len(raw["task_submission"]) == 0 {
		return h.taskFileResources(r.Context(), key, id, raw)
	}
	var submission taskSubmission
	var currentID string
	_ = json.Unmarshal(raw["submission_id"], &currentID)
	if json.Unmarshal(raw["task_submission"], &submission) != nil || submission.ID == "" || submission.ID != currentID {
		return nil, errors.New("accepted submission identity unavailable")
	}
	var index taskFileIndex
	if len(submission.Request.Artifacts) > 0 && json.Unmarshal(raw["task_files"], &index) != nil {
		return nil, errors.New("accepted artifact index unavailable")
	}
	heads := map[string]string{}
	for _, identity := range submission.Request.Artifacts {
		if len(selected) > 0 && !slices.Contains(selected, identity) {
			continue
		}
		file, exists := index.Artifacts[identity]
		if !exists || file.Kind != "output" || heads[file.Name] != "" {
			return nil, errors.New("accepted artifact reference unavailable or ambiguous")
		}
		heads[file.Name] = identity
	}
	if index.Artifacts == nil {
		index.Artifacts = map[string]publishedTaskFile{}
	}
	index.Heads = heads
	projection := make(map[string]json.RawMessage, len(raw))
	for k, v := range raw {
		projection[k] = v
	}
	projection["task_files"], _ = json.Marshal(index)
	return h.taskFileResources(r.Context(), key, id, projection)
}

func appendTaskOperationHistory(task map[string]any, from, to, action, actor string) {
	history, _ := task["history"].([]any)
	seq, _ := task["history_seq"].(float64)
	if seq < float64(len(history)) {
		seq = float64(len(history))
	}
	for _, entry := range history {
		if item, ok := entry.(map[string]any); ok {
			if value, ok := item["seq"].(float64); ok && value > seq {
				seq = value
			}
		}
	}
	seq++
	history = append(history, map[string]any{"seq": seq, "from": from, "to": to, "action": action, "actor": actor, "ts": time.Now().UTC().Format(time.RFC3339)})
	if len(history) > 50 {
		history = history[len(history)-50:]
	}
	task["history_seq"], task["history"] = seq, history
}

// readProjectMetaDocument reads a project meta document through the active
// state backend. On R1 stacks the task seam only serves task keys, so the
// project document comes from the service project API with a system claim; the
// file backend keeps reading the same object.
func (h *ProjectHandler) readProjectMetaDocument(ctx context.Context, projectID, projectKey string) ([]byte, error) {
	if h.taskState != nil {
		if data, _, err := h.taskState.ReadTask(ctx, projectKey); err == nil {
			return data, nil
		}
	}
	if h.taskForgeReader != nil {
		claims := taskforge.Claims{
			ActorType: taskforge.ActorSystem,
			ActorID:   "controller-task-state",
			Audience:  h.taskForgeClaimsAudience,
			IssuedAt:  time.Now().Unix(),
		}
		data, err := h.taskForgeReader.GetProjectMeta(taskforge.WithClaims(ctx, claims), projectID)
		if err == nil {
			return data, nil
		}
		if taskforge.HTTPStatus(err) == http.StatusConflict {
			// Same key/alias in two addressable scopes: admission must not
			// guess which project row the task belongs to.
			return nil, fmt.Errorf("%w: project %q", ErrProjectRefAmbiguous, projectID)
		}
	}
	return h.oss.GetObject(ctx, projectKey)
}

// taskExecutionAdmission shares decision and Project gates across public execution actions.
func (h *ProjectHandler) taskExecutionAdmission(w http.ResponseWriter, r *http.Request, key string, task map[string]any) bool {
	if status, message := h.taskExecutionAdmissionFailure(r.Context(), key, task); status != 0 {
		writeError(w, status, message)
		return false
	}
	return true
}

func (h *ProjectHandler) taskExecutionAdmissionFailure(ctx context.Context, key string, task map[string]any) (int, string) {
	if decision := coordinationString(task, "decision_status"); decision != "" && decision != "open" {
		return 409, "task requires a decision before execution"
	}
	if projectID := coordinationString(task, "project_id"); projectID != "" {
		if !isSafeTaskID(projectID) {
			return 409, "invalid project membership"
		}
		projectKey := path.Join(path.Dir(path.Dir(path.Dir(key))), "projects", projectID, "meta.json")
		body, err := h.readProjectMetaDocument(ctx, projectID, projectKey)
		var project map[string]any
		if errors.Is(err, ErrProjectRefAmbiguous) {
			return 409, "project reference is ambiguous"
		}
		if err != nil || json.Unmarshal(body, &project) != nil {
			return 503, "project membership unavailable"
		}
		// Service project views carry project_uid (canonical) + project_key;
		// legacy documents carry project_id. The read above was addressed by
		// the task's project_id and the service resolved it (uid, key, or
		// alias), so a service view returned for that ref belongs to the same
		// project even when an alias does not string-equal project_uid. A
		// legacy document must still match by project_id/project_key — never
		// compare across namespaces.
		matched := projectDocMatchesRef(project, projectID)
		if !matched && projectDocIsServiceView(project) {
			matched = true
		}
		if !matched || coordinationString(project, "status") != "active" {
			return 409, "project membership is not active"
		}
	}

	return 0, ""
}

// A structural amendment has no rejected candidate. Bind each child to the
// archived decision and the same node identity used to build the replacement DAG.
func matchesAmendedAssignment(base, task map[string]any, room string, node projectTaskMeta, attempt taskBeginAttempt) bool {
	if room == "" || base["room_id"] != room || task["room_id"] != room ||
		coordinationString(task, "team_id") == "" || base["team_id"] != task["team_id"] ||
		attempt.Status != "revision" || base["task_review"] != nil || base["task_submission"] != nil ||
		coordinationString(base, "submission_id") != "" || attempt.AssignedTo == "" || base["assigned_to"] != attempt.AssignedTo ||
		node.StepID != coordinationString(task, "step_id") {
		return false
	}
	var change taskReview
	encoded, _ := json.Marshal(base["task_revision"])
	if json.Unmarshal(encoded, &change) != nil || change.Accepted || change.Status != "revision" || change.ID != attempt.ReviewID ||
		change.SubmissionID != "" || change.ReplacementSpec == "" || len(change.ID) < 8 {
		return false
	}
	if change.RetryExecution {
		authorized := strings.HasPrefix(change.Actor, "admin:") || strings.HasPrefix(change.Actor, "team-admin:") || strings.HasPrefix(change.Actor, "leader:")
		return authorized && len(change.ReplacementNodes) == 0 &&
			node.AssignedTo == attempt.AssignedTo && node.StepID == coordinationString(base, "step_id") &&
			node.TaskID == taskReplacementID(base, change) && node.Spec == retryAssignmentSpec(base, change)
	}
	if !strings.HasPrefix(change.Actor, "leader:") {
		return false
	}
	for i, correction := range change.ReplacementNodes {
		if node.StepID == "revision-"+change.ID[:8]+"-"+correction.ID && correction.AssignedTo == node.AssignedTo &&
			node.TaskID == replacementNodeID(base, change, i, correction.ID) {
			return true
		}
	}
	return false
}
