package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Execution is part of the task CAS, never the notification outbox lease.
// A replacement can take over only after the backend reports another start.
type taskRetiredRun struct {
	Generation uint64 `json:"generation"`
	Kind       string `json:"kind"`
}

type taskExecution struct {
	Progress     *progressWindow   `json:"progress_window,omitempty"`
	Guard        *executionGuard   `json:"guard,omitempty"`
	ClaimedAt    string            `json:"claimed_at,omitempty"`
	Interrupted  *taskOperation    `json:"interrupted_operation,omitempty"`
	Verification *taskVerification `json:"verification,omitempty"`
	RetiredRuns  []taskRetiredRun  `json:"retired_runs,omitempty"`
	Generation   uint64            `json:"generation"`
	InstanceID   string            `json:"instance_id"`
	ProcessID    string            `json:"process_id"`
	Runtime      string            `json:"runtime"`
	State        string            `json:"state"`
	Checkpoint   *taskCheckpoint   `json:"checkpoint,omitempty"`
	HandoffID    string            `json:"handoff_id,omitempty"`
	// The process generation that saved the current reply. Only its own
	// acknowledged final callback can seal its native turn.
	ReplyGeneration  uint64 `json:"reply_generation,omitempty"`
	MessageAttempts  int    `json:"message_attempts,omitempty"`
	RecoveryFailures int    `json:"recovery_failures,omitempty"`
	FailureReason    string `json:"failure_reason,omitempty"`
}

type taskArtifact struct {
	Key    string `json:"key"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type taskOperation struct {
	ID       string `json:"id"`
	State    string `json:"state"` // started, unknown, verified
	Evidence string `json:"evidence,omitempty"`
}

type matrixReplyAttempt struct {
	State  string `json:"state"`
	User   string `json:"user_id,omitempty"`
	Device string `json:"device_id,omitempty"`
}

type taskCheckpoint struct {
	outcome        string
	failedBatch    bool                // derived only from validated evidence, never wire input
	Version        uint64              `json:"version"`
	CompletedSteps []string            `json:"completed_steps"`
	RemainingSteps []string            `json:"remaining_steps"`
	Operation      *taskOperation      `json:"operation,omitempty"`
	Artifacts      []taskArtifact      `json:"artifacts"`
	Result         *taskArtifact       `json:"result,omitempty"`
	Delivery       string              `json:"delivery,omitempty"` // pending, delivered
	ReplyTxn       string              `json:"reply_txn,omitempty"`
	ReplyAttempt   *matrixReplyAttempt `json:"reply_attempt,omitempty"`
	ReplyEvent     string              `json:"reply_event,omitempty"`
	SavedAt        string              `json:"saved_at"`
}

type TaskRecoveryHandler struct {
	tasks    *TaskHandler
	deps     ServerDeps
	instance func(context.Context, *authpkg.CallerIdentity) (string, string, error)
}

func NewTaskRecoveryHandler(tasks *TaskHandler, deps ServerDeps) *TaskRecoveryHandler {
	h := &TaskRecoveryHandler{tasks: tasks, deps: deps}
	return h
}

// recoveryCutover reports whether the recovery endpoints should address the
// task/v1 state backend seam instead of OSS directly. The flag is
// staged: off keeps the legacy object-store behavior byte-identical.
func (h *TaskRecoveryHandler) recoveryCutover() bool {
	return h.deps.TaskForgeRecoveryCutover && h.deps.TaskStateBackend != nil
}

func (h *TaskRecoveryHandler) worker(ctx context.Context, caller *authpkg.CallerIdentity) (*v1beta1.Worker, error) {
	reader := client.Reader(h.deps.Client)
	if h.deps.APIReader != nil {
		reader = h.deps.APIReader
	}
	var worker v1beta1.Worker
	err := reader.Get(ctx, client.ObjectKey{Namespace: h.deps.Namespace, Name: caller.Username}, &worker)
	if err == nil {
		return &worker, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	return NewCoordinationHandler(h.deps).worker(ctx, caller.Username)
}

func (h *TaskRecoveryHandler) resolveInstance(ctx context.Context, caller *authpkg.CallerIdentity, worker *v1beta1.Worker) (string, string, error) {
	if h.instance != nil {
		return h.instance(ctx, caller)
	}
	if worker != nil {
		return h.runningWorkerInstance(ctx, worker)
	}
	return h.currentInstance(ctx, caller)
}

func recoveryCaller(caller *authpkg.CallerIdentity) bool {
	return caller != nil && (caller.Role == authpkg.RoleWorker || caller.Role == authpkg.RoleTeamLeader) && caller.Team != ""
}

func (h *TaskRecoveryHandler) currentInstance(ctx context.Context, caller *authpkg.CallerIdentity) (string, string, error) {
	if h.deps.Backend == nil || caller == nil || (caller.Role != authpkg.RoleWorker && caller.Role != authpkg.RoleTeamLeader) {
		return "", "", fmt.Errorf("managed worker backend required")
	}
	w, err := h.worker(ctx, caller)
	if err != nil {
		return "", "", err
	}
	return h.runningWorkerInstance(ctx, w)
}

func (h *TaskRecoveryHandler) runningWorkerInstance(ctx context.Context, w *v1beta1.Worker) (string, string, error) {
	b, err := h.workerBackend(ctx, w)
	if err != nil {
		return "", "", err
	}
	status, err := b.Status(ctx, w.Name)
	if err != nil {
		return "", "", err
	}
	if status == nil || status.InstanceID == "" || (status.Status != backend.StatusRunning && status.Status != backend.StatusStarting && status.Status != backend.StatusReady) {
		return "", "", fmt.Errorf("current worker start cannot be verified")
	}
	if status.Runtime == "" || !backend.ValidProcessRuntime(status.Runtime) {
		return "", "", fmt.Errorf("current worker Harness cannot be verified; recreate the instance with runtime identity")
	}
	return b.Name() + "/" + status.InstanceID, service.WorkerHarnessRuntime(status.Runtime), nil
}

func (h *TaskRecoveryHandler) workerBackend(ctx context.Context, w *v1beta1.Worker) (backend.WorkerBackend, error) {
	if h.deps.Backend == nil {
		return nil, fmt.Errorf("worker backend unavailable")
	}
	var err error
	recorded := w.Status.BackendRuntime
	if recorded == "" {
		recorded = w.Spec.GetBackendRuntime()
	}
	var b backend.WorkerBackend
	if recorded == "" {
		b = h.deps.Backend.DetectWorkerBackend(ctx)
	} else if recorded == "pod" {
		b, err = h.deps.Backend.GetWorkerBackend(ctx, "k8s")
		if err != nil {
			b, err = h.deps.Backend.GetWorkerBackend(ctx, "docker")
		}
	} else {
		b, err = h.deps.Backend.GetBackendForType(ctx, recorded)
	}
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, fmt.Errorf("worker backend unavailable")
	}
	return b, nil
}

func taskAssignedTo(task map[string]json.RawMessage, names ...string) bool {
	var assigned string
	_ = json.Unmarshal(task["assigned_to"], &assigned)
	for _, name := range names {
		if name != "" && assigned == name {
			return true
		}
	}
	return false
}

func (h *TaskRecoveryHandler) owns(ctx context.Context, caller *authpkg.CallerIdentity, task map[string]json.RawMessage) bool {
	if taskAssignedTo(task, caller.Username, caller.WorkerName, caller.MatrixUserID) {
		return true
	}
	if h.deps.Client != nil || h.deps.APIReader != nil {
		w, err := NewCoordinationHandler(h.deps).worker(ctx, caller.Username)
		return err == nil && taskAssignedTo(task, w.Name, w.Spec.EffectiveWorkerName(w.Name), w.Status.MatrixUserID)
	}
	return false
}

// A later chat turn can submit after the execution already sent a progress
// reply. The handoff flag is cleared atomically with its own acknowledgement,
// so an older delivered checkpoint cannot satisfy a still-pending handoff.
func needsHandoffReply(task map[string]json.RawMessage, cp *taskCheckpoint) bool {
	if cp == nil || cp.Delivery != "delivered" || unresolvedOperation(cp) {
		return false
	}
	var handoff taskHandoff
	var submissionID string
	return json.Unmarshal(task["task_handoff"], &handoff) == nil && handoff.AwaitingReply &&
		json.Unmarshal(task["submission_id"], &submissionID) == nil && submissionID != "" && handoff.SubmissionID == submissionID
}

func recoveryStatus(task map[string]json.RawMessage) bool {
	// A main Task belongs to Leader coordination, never Worker execution.
	var kind string
	_ = json.Unmarshal(task["task_kind"], &kind)
	if kind == "main" {
		return false
	}
	var status string
	_ = json.Unmarshal(task["status"], &status)
	if status == "assigned" || status == "in_progress" {
		return true
	}
	var execution taskExecution
	if json.Unmarshal(task["execution"], &execution) != nil || execution.Generation == 0 {
		return false
	}
	var report taskSubmission
	if json.Unmarshal(task["task_submission"], &report) == nil && report.RecoveryIssue != nil && report.Generation == execution.Generation {
		return false
	}
	if unresolvedOperation(execution.Checkpoint) {
		var submitted taskSubmission
		if json.Unmarshal(task["task_submission"], &submitted) == nil &&
			submitted.Generation == execution.Generation &&
			submitted.PendingOperationID == execution.Checkpoint.Operation.ID {
			return false // The report closed the phase; keep the tool evidence intact.
		}
	}
	// Acceptance may race a crash between saving the answer and sending
	// its Matrix reply. A completed Task is eligible for delivery only.
	if status == "submitted" {
		return true
	}
	if status != "completed" {
		return false
	}
	if cp := execution.Checkpoint; cp != nil {
		// Direct handoff commits before the native submit callback returns.
		// Keep the owned operation discoverable so its exact return can close;
		// claim still fences an unknown outcome and never restarts its tools.
		var handoff taskHandoff
		var submissionID string
		_ = json.Unmarshal(task["submission_id"], &submissionID)
		if json.Unmarshal(task["task_handoff"], &handoff) == nil && handoff.SubmissionID != "" && handoff.SubmissionID == submissionID && unresolvedOperation(cp) {
			return true
		}
		if (cp.Delivery == "pending" && cp.Result != nil) || needsHandoffReply(task, cp) {
			return true
		}
		if cp.Result != nil || cp.Delivery != "" || unresolvedOperation(cp) {
			return false
		}
	}
	// The Leader can accept the canonical report before the native callback
	// records the reply. Claim verifies the persisted bytes before delivery.
	var taskID, submissionID, reportPath string
	_ = json.Unmarshal(task["task_id"], &taskID)
	_ = json.Unmarshal(task["submission_id"], &submissionID)
	_ = json.Unmarshal(task["result_path"], &reportPath)
	return taskID != "" && submissionID != "" && path.Clean(reportPath) == reportPath &&
		strings.HasPrefix(reportPath, "shared/tasks/"+taskID+"/")
}

// ListRecoverableTasks grants only self discovery; Project list stays closed.
// Namespace is fixed by this Controller and teams come from the bearer identity.
func (h *TaskRecoveryHandler) ListRecoverableTasks(w http.ResponseWriter, r *http.Request) {
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil || (caller.Role != authpkg.RoleWorker && caller.Role != authpkg.RoleTeamLeader) || (caller.ServiceAccountNamespace != "" && caller.ServiceAccountNamespace != h.deps.Namespace) {
		writeError(w, 403, "team worker identity required")
		return
	}
	if caller.Team == "" {
		httputil.WriteJSON(w, 200, map[string]any{"tasks": []any{}})
		return
	}
	query := r.URL.Query()
	taskID, team := query.Get("task_id"), query.Get("team")
	if query.Has("task_id") && (!coordinationSafeID.MatchString(taskID) || !query.Has("team") || query.Get("leaderChecks") == "1") {
		writeError(w, 400, "expected a task identity and team without leader checks")
		return
	}
	instance, runtime, err := h.resolveInstance(r.Context(), caller, nil)
	if err != nil {
		writeError(w, 503, err.Error())
		return
	}
	var checks []leaderTaskCheck
	var sink *[]leaderTaskCheck
	if caller.Role == authpkg.RoleTeamLeader && query.Get("leaderChecks") == "1" {
		sink = &checks
	}
	tasks, err := h.discoverTasks(r.Context(), caller, sink, taskID, team)
	if err != nil {
		writeError(w, 503, err.Error())
		return
	}
	out := map[string]any{"tasks": tasks, "instance_id": instance, "runtime": runtime}
	if len(checks) > 0 {
		out["leader_checks"] = checks
	}
	httputil.WriteJSON(w, 200, out)
}

type taskRecoveryItem struct {
	ETag string                     `json:"etag"`
	Task map[string]json.RawMessage `json:"task"`
	Team string                     `json:"team_id"`
}

func (h *TaskRecoveryHandler) discoverRecoverableTasks(ctx context.Context, caller *authpkg.CallerIdentity) ([]taskRecoveryItem, error) {
	return h.discoverTasks(ctx, caller, nil, "", "")
}

type leaderTaskCheck struct {
	TaskID     string `json:"task_id"`
	MainID     string `json:"main_task_id"`
	Room       string `json:"room_id"`
	Generation uint64 `json:"generation"`
	Reply      string `json:"reply_event"`
	Amendment  string `json:"amendment,omitempty"`
}

// Project only references for the owning Leader. Discovery does not claim
// another Worker's execution, send a message or change a task.
func (h *TaskRecoveryHandler) leaderCheck(ctx context.Context, key string, task map[string]json.RawMessage, owners []string) *leaderTaskCheck {
	var intents map[string]taskNotificationIntent
	if json.Unmarshal(task["task_notifications"], &intents) != nil {
		return nil
	}
	run, saved := pendingTaskReply(key, task, intents)
	if run == nil || time.Since(saved) < 20*time.Second {
		return nil
	}
	ev := intents["assigned"].Event
	var planID, room string
	if json.Unmarshal(task["task_plan_id"], &planID) != nil || planID == "" || json.Unmarshal(task["room_id"], &room) != nil || room == "" {
		return nil
	}
	main, plan, _, _, err := h.tasks.readTaskPlan(ctx, path.Join(path.Dir(path.Dir(key)), ev.MainTaskID, "meta.json"), planID)
	if err != nil || main["status"] != "in_progress" || main["task_id"] != ev.MainTaskID || main["task_cancellation"] != nil || plan.RoomID != room ||
		coordinationMap(coordinationMap(main, "task_attempts"), ev.TaskID) != nil {
		return nil
	}
	var child map[string]any
	raw, _ := json.Marshal(task)
	if json.Unmarshal(raw, &child) != nil || child["main_task_id"] != ev.MainTaskID || !taskReviewMembership(main, child) {
		return nil
	}
	for _, owner := range owners {
		if owner != "" && owner == main["assigned_to"] {
			previous := run.Checkpoint.ReplyEvent
			if !h.tasks.reviewEvidence(ctx, task, intents, run, room, plan.ActorName, 20*time.Second) {
				return nil
			}
			var amendment string
			if previous != run.Checkpoint.ReplyEvent {
				_ = json.Unmarshal(task["amend_notification"], &amendment)
			}
			return &leaderTaskCheck{ev.TaskID, ev.MainTaskID, room, run.Generation, run.Checkpoint.ReplyEvent, amendment}
		}
	}
	return nil
}

func (h *TaskRecoveryHandler) discoverTasks(ctx context.Context, caller *authpkg.CallerIdentity, checks *[]leaderTaskCheck, targetID, targetTeam string) ([]taskRecoveryItem, error) {
	prefixes, aliases, err := h.tasks.taskMetaPrefixes(ctx)
	if err != nil {
		return nil, errors.New("task scopes unavailable")
	}
	owners, err := h.recoveryOwners(ctx, caller)
	if err != nil {
		return nil, err
	}
	tasks := []taskRecoveryItem{}
	seen := map[string]bool{}
	for _, prefix := range prefixes {
		team := candidateTeam(prefix)
		if !callerMatchesStorageTeam(caller, team, aliases) {
			continue
		}
		if h.recoveryCutover() {
			// the recovery cutover staged cutover: task documents come from the state backend
			// (service task rows on the service-authoritative stack). A listing
			// failure must never blind discovery — fall through to the classic
			// object scan for this scope.
			refs, lerr := h.deps.TaskStateBackend.ListTaskDocs(ctx, team)
			println("DBG ListTaskDocs team=", team, "refs=", len(refs), "err=", fmt.Sprint(lerr))
			if lerr == nil {
				for _, ref := range refs {
					if seen[ref.Key] {
						continue
					}
					seen[ref.Key] = true
					var task map[string]json.RawMessage
					if json.Unmarshal(ref.Data, &task) != nil {
						return nil, errors.New("task snapshot unavailable")
					}
					var taskID string
					_ = json.Unmarshal(task["task_id"], &taskID)
					if taskID != path.Base(path.Dir(ref.Key)) {
						return nil, errors.New("task identity does not match storage scope")
					}
					if !recoveryStatus(task) || !taskAssignedTo(task, owners...) {
						continue
					}
					tasks = append(tasks, taskRecoveryItem{Team: team, Task: task, ETag: ref.Version})
				}
				continue
			}
			log.Log.WithName("task-recovery").Info("recovery cutover: backend listing failed, falling back to object scan", "team", team, "error", lerr.Error())
		}
		// A native hook already knows its task. Resolve only inside trusted
		// prefixes and share all recovery, ownership and plan checks below.
		var children []string
		if targetID != "" {
			if team != targetTeam {
				continue
			}
			children = []string{targetID + "/"}
		} else {
			children, err = h.tasks.oss.ListObjects(ctx, prefix)
			println("DBG scan prefix=", prefix, "children=", len(children), "err=", fmt.Sprint(err))
			if err != nil {
				return nil, errors.New("task discovery unavailable")
			}
		}
		for _, child := range children {
			key, ok := metaKeyFromListResult(prefix, child)
			println("DBG child=", child, "key=", key, "ok=", fmt.Sprint(ok))
			if !ok {
				continue
			}
			data, err := h.tasks.oss.GetObject(ctx, key)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			var task map[string]json.RawMessage
			if err != nil || json.Unmarshal(data, &task) != nil {
				return nil, errors.New("task snapshot unavailable")
			}
			var taskID string
			_ = json.Unmarshal(task["task_id"], &taskID)
			if taskID != path.Base(path.Dir(key)) {
				return nil, errors.New("task identity does not match storage scope")
			}
			if checks != nil && caller.Role == authpkg.RoleTeamLeader && !taskAssignedTo(task, owners...) && len(*checks) < 32 {
				if check := h.leaderCheck(ctx, key, task, owners); check != nil {
					*checks = append(*checks, *check)
				}
			}
			if !recoveryStatus(task) || !taskAssignedTo(task, owners...) {
				continue
			}
			superseded, err := h.tasks.checkTaskExecution(ctx, key, task, requiresActiveTask(task))
			if errors.Is(err, errMainPaused) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if superseded {
				continue
			}
			tasks = append(tasks, taskRecoveryItem{Team: team, Task: task, ETag: contentETag(data)})
		}
	}
	sort.Slice(tasks, func(i, j int) bool {
		a, _ := json.Marshal(tasks[i])
		b, _ := json.Marshal(tasks[j])
		return string(a) < string(b)
	})
	return tasks, nil
}

func unresolvedOperation(cp *taskCheckpoint) bool {
	return cp != nil && cp.Operation != nil && cp.Operation.State != "verified"
}

func (h *TaskRecoveryHandler) validateCheckpoint(ctx context.Context, key string, old, cp *taskCheckpoint) error {
	var store oss.StorageClient
	if h.tasks != nil {
		store = h.tasks.oss
	}
	root := path.Dir(key) + "/"
	return validateWorkCheckpoint(ctx, store, key, root, root+"checkpoints/tools-", old, cp)
}

// UpdateExecution changes only the execution record in the versioned task.
// Project is intentionally absent from the durable identity.
func (h *TaskRecoveryHandler) UpdateExecution(w http.ResponseWriter, r *http.Request) {
	if !coordinationSafeID.MatchString(r.PathValue("id")) {
		writeError(w, 400, "invalid task identity")
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	if !recoveryCaller(caller) || (caller.ServiceAccountNamespace != "" && caller.ServiceAccountNamespace != h.deps.Namespace) {
		writeError(w, 403, "team worker identity required")
		return
	}
	if r.Header.Get("If-Match") == "" {
		writeError(w, 428, "read the authoritative task ETag first")
		return
	}
	var input struct {
		Action     string          `json:"action"`
		InstanceID string          `json:"instance_id"`
		ProcessID  string          `json:"process_id"`
		Checkpoint *taskCheckpoint `json:"checkpoint"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, taskMetaCommitMaxBytes))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || input.ProcessID == "" || len(input.ProcessID) > 256 {
		writeError(w, 400, "invalid execution request")
		return
	}
	key, team, ok := h.tasks.resolveTaskMetaCommitKey(w, r, r.PathValue("id"))
	if !ok {
		return
	}
	var data []byte
	var version string
	var err error
	if h.recoveryCutover() {
		// the recovery cutover: the backend version token is the domain CAS token (file
		// backend: content ETag — the legacy check below stays byte-identical;
		// r1 backend: tasks.version rendered as a base-10 string).
		data, version, err = h.deps.TaskStateBackend.ReadTask(r.Context(), key)
		if err != nil {
			writeError(w, 503, "task snapshot unavailable")
			return
		}
	} else {
		data, err = h.tasks.oss.GetObject(r.Context(), key)
		if err != nil {
			writeError(w, 503, "task snapshot unavailable")
			return
		}
	}
	var task map[string]json.RawMessage
	if json.Unmarshal(data, &task) != nil {
		writeError(w, 503, "task snapshot unavailable")
		return
	}
	if version == "" {
		version = contentETag(data)
	}
	if r.Header.Get("If-Match") != version {
		writeMetaConflict(w)
		return
	}
	var taskID string
	_ = json.Unmarshal(task["task_id"], &taskID)
	if taskID != r.PathValue("id") {
		writeError(w, 409, "task identity changed")
		return
	}
	if !h.owns(r.Context(), caller, task) {
		writeError(w, 403, "task is not assigned to you")
		return
	}
	if !recoveryStatus(task) {
		writeError(w, 409, "task is not recoverable")
		return
	}
	starting := (input.Action == "claim" || input.Action == "resume_interrupted") && requiresActiveTask(task)
	if superseded, err := h.tasks.checkTaskExecution(r.Context(), key, task, starting); errors.Is(err, errMainPaused) {
		writeError(w, 409, err.Error())
		return
	} else if err != nil {
		writeError(w, 503, "main task plan unavailable")
		return
	} else if superseded {
		writeError(w, 409, "task execution was superseded by rework")
		return
	}
	instance, runtime, err := h.resolveInstance(r.Context(), caller, nil)
	if err != nil {
		writeError(w, 503, err.Error())
		return
	}
	if input.InstanceID != instance {
		writeError(w, 409, "worker instance changed")
		return
	}
	var execution taskExecution
	if raw := task["execution"]; len(raw) > 0 && json.Unmarshal(raw, &execution) != nil {
		writeError(w, 409, "invalid authoritative execution record")
		return
	}
	var status, assignee string
	_ = json.Unmarshal(task["assigned_to"], &assignee)
	_ = json.Unmarshal(task["status"], &status)
	if status == "completed" && input.Action != "claim" {
		cp := execution.Checkpoint
		if input.Action != "checkpoint" || cp == nil || cp.Delivery != "pending" || cp.Result == nil {
			writeError(w, 409, "a completed Task permits only delivery recovery")
			return
		}
	}
	name := caller.Username
	if h.deps.Client != nil || h.deps.APIReader != nil {
		worker, err := NewCoordinationHandler(h.deps).worker(r.Context(), caller.Username)
		if err != nil {
			writeError(w, 403, "Worker identity unavailable")
			return
		}
		name = worker.Spec.EffectiveWorkerName(worker.Name)
	}
	start := service.WorkerStart{InstanceID: instance, ProcessID: input.ProcessID, Runtime: runtime}
	op, err := executionHandoff(r.Context(), h.tasks.oss, name, start)
	if err != nil {
		writeHandoffAdmissionError(w, err)
		return
	}
	admission := input.Action
	if admission == "resume_interrupted" {
		admission = "claim"
	}
	if err := checkHandoffExecution(op, start, admission); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	sameProcess := execution.InstanceID == instance && execution.ProcessID == input.ProcessID
	if input.Action == "preparation_failed" {
		var child map[string]any
		if !sameProcess || input.Checkpoint != nil || (status != "assigned" && status != "in_progress") ||
			execution.State != "active" || unresolvedOperation(execution.Checkpoint) || json.Unmarshal(data, &child) != nil {
			writeError(w, 409, "preparation failure no longer matches the claim")
			return
		}
		if !canReportBlocker(child, execution) || coordinationString(child, "task_plan_id") == "" || execution.Interrupted != nil {
			writeError(w, 409, "execution requires a different recovery path")
			return
		}
		if execution.Guard == nil {
			execution.Guard = &executionGuard{}
		}
		execution.Guard.Preparation++
		if execution.Guard.Preparation < failureLimit {
			task["execution"], _ = json.Marshal(execution)
			next, _ := json.Marshal(task)
			strict, ok := h.tasks.oss.(conditionalWriter)
			if !ok || strict.PutObjectIfMatchStrict(r.Context(), key, next, contentETag(data)) != nil {
				writeMetaConflict(w)
				return
			}
			httputil.WriteJSON(w, 200, map[string]any{"issue": executionProblem(execution)})
			return
		}
		child["execution"] = execution
		h.tasks.reportExecutionBlocker(w, r, key, team, data, child, execution, authzActor(caller), "", false)
		return
	}
	spec, err := h.tasks.oss.GetObject(r.Context(), path.Dir(key)+"/spec.md")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		writeError(w, 503, "task description unavailable")
		return
	}
	var savedResult string
	if cp := execution.Checkpoint; cp != nil && cp.Result != nil && cp.Delivery == "pending" {
		result, err := h.tasks.oss.GetObject(r.Context(), cp.Result.Key)
		sum := sha256.Sum256(result)
		if err != nil || int64(len(result)) != cp.Result.Size || hex.EncodeToString(sum[:]) != cp.Result.SHA256 {
			writeError(w, 409, "saved result is unavailable or changed")
			return
		}
		savedResult = string(result)
	}
	if admission == "claim" && !canClaimSavedReply(r, execution.Checkpoint) {
		writeError(w, 409, "this saved result requires device-scoped Matrix delivery")
		return
	}
	switch input.Action {
	case "resume_interrupted":
		// A replacement Worker can perform independent work after looking for a
		// receipt. Preserve the original uncertainty outside the active tool slot.
		v, cp := execution.Verification, execution.Checkpoint
		if !sameProcess || status != "in_progress" || execution.State != "needs_verification" ||
			v == nil || !v.Replaced || v.Attempts < 2 || !time.Now().Before(v.Deadline) ||
			!unresolvedOperation(cp) || cp.Operation.ID != v.Operation || cp.Delivery != "" || cp.Result != nil ||
			execution.Interrupted != nil || !strings.HasPrefix(v.Operation, "tools:") ||
			v.Assignee != assignee || task["task_cancellation"] != nil || task["task_submission"] != nil {
			writeError(w, 409, "interrupted operation changed or still under verification")
			return
		}
		execution.Interrupted = cp.Operation
		cp.Operation = nil
		cp.Version++
		execution.State = "active"
	case "claim":
		restart := sameProcess && execution.State == "released" && (status == "assigned" || status == "in_progress") && (execution.Checkpoint == nil || execution.Checkpoint.Result == nil)
		if !sameProcess || restart {
			if !sameProcess && execution.InstanceID == instance {
				writeError(w, 409, "another process owns this live instance")
				return
			}
			// Older adapters recorded an interruption itself as an unknown operation.
			// A real operation has its own ID and remains subject to verification.
			if cp := execution.Checkpoint; cp != nil && cp.Operation != nil &&
				cp.Operation.State == "unknown" && cp.Operation.Evidence == "" &&
				cp.Operation.ID == "native-turn:"+execution.ProcessID {
				cp.Operation = nil
				cp.Version++
			}
			execution.HandoffID = ""
			if execution.Generation > 0 {
				kind := "failed"
				if cp := execution.Checkpoint; cp != nil && cp.Result != nil && !unresolvedOperation(cp) {
					kind = "quiet"
				}
				execution.RetiredRuns = append(execution.RetiredRuns, taskRetiredRun{Generation: execution.Generation, Kind: kind})
			}
			execution.Generation++
			execution.ClaimedAt = time.Now().UTC().Format(time.RFC3339Nano)
			execution.InstanceID, execution.ProcessID, execution.Runtime = instance, input.ProcessID, runtime
		}
		execution.State = "active"
		if unresolvedOperation(execution.Checkpoint) {
			execution.State = "needs_verification"
		}
	case "checkpoint", "release":
		if !sameProcess || execution.State == "released" {
			writeError(w, 409, "execution ownership changed")
			return
		}
		if cp := execution.Checkpoint; cp != nil && cp.Delivery == "pending" && (input.Action != "checkpoint" || !savedReplyUpdateOnly(cp, input.Checkpoint)) {
			writeError(w, 409, "a saved Task result permits only acknowledgement of its reply")
			return
		}
		if err := h.validateCheckpoint(r.Context(), key, execution.Checkpoint, input.Checkpoint); err != nil {
			writeError(w, 409, err.Error())
			return
		}
		if warn, stop := execution.guardTool(input.Checkpoint); warn || stop {
			if warn {
				task["execution"], _ = json.Marshal(execution)
				next, _ := json.Marshal(task)
				strict, ok := h.tasks.oss.(conditionalWriter)
				if !ok || strict.PutObjectIfMatchStrict(r.Context(), key, next, contentETag(data)) != nil {
					writeMetaConflict(w)
					return
				}
				writeError(w, 409, toolWarning)
				return
			}
			var child map[string]any
			if json.Unmarshal(data, &child) != nil || status != "in_progress" {
				writeError(w, 409, "execution changed")
				return
			}
			h.tasks.reportExecutionBlocker(w, r, key, team, data, child, execution, authzActor(caller), "", true)
			return
		}
		if op == nil && (status == "assigned" || status == "in_progress") && execution.observeTurn(input.Checkpoint, input.Action == "release") {
			var child map[string]any
			if json.Unmarshal(data, &child) == nil && canReportBlocker(child, execution) && coordinationString(child, "task_plan_id") != "" {
				execution.Checkpoint = input.Checkpoint
				execution.State = "released"
				child["execution"] = execution
				h.tasks.reportExecutionBlocker(w, r, key, team, data, child, execution, authzActor(caller), "", false)
				return
			}
		}
		if previous := execution.Checkpoint; previous == nil || previous.Delivery != "pending" {
			execution.ReplyGeneration = 0
			if input.Checkpoint.Delivery == "pending" {
				execution.ReplyGeneration = execution.Generation
			}
		}
		execution.observeCheckpoint(input.Checkpoint)
		execution.Checkpoint = input.Checkpoint
		execution.State = "active"
		if unresolvedOperation(input.Checkpoint) {
			execution.State = "needs_verification"
		}
		if input.Action == "release" {
			if unresolvedOperation(input.Checkpoint) {
				writeError(w, 409, "cannot release an unverified operation")
				return
			}
			execution.State = "released"
		}
	default:
		writeError(w, 400, "unsupported execution action")
		return
	}
	// Only an explicit recovery claim starts the grace period. A running
	// tool checkpoint, even a very old one, does not establish interruption.
	if !unresolvedOperation(execution.Checkpoint) {
		execution.Verification = nil
	} else if input.Action == "claim" && status == "in_progress" {
		var main string
		_ = json.Unmarshal(task["main_task_id"], &main)
		if main != "" && !execution.admitVerification(time.Now().UTC(), caller, assignee) {
			writeError(w, 409, "verification already scheduled")
			return
		}
		if main != "" && !sameProcess && execution.Generation > 1 {
			execution.Verification.Replaced = true
		}
	}
	var submissionID string
	_ = json.Unmarshal(task["submission_id"], &submissionID)
	if input.Action == "claim" && (status == "submitted" || status == "completed") &&
		(execution.Checkpoint == nil || execution.Checkpoint.Result == nil || needsHandoffReply(task, execution.Checkpoint)) {
		old := execution.Checkpoint
		if unresolvedOperation(old) || submissionID == "" {
			writeError(w, 409, "verify the submitted operation and result before delivery")
			return
		}
		var reportPath string
		_ = json.Unmarshal(task["result_path"], &reportPath)
		prefix := "shared/tasks/" + taskID + "/"
		if reportPath == "" {
			reportPath = prefix + "result.md"
		}
		if path.Clean(reportPath) != reportPath || !strings.HasPrefix(reportPath, prefix) {
			writeError(w, 409, "submitted report must belong to the same Task")
			return
		}
		resultKey := path.Dir(key) + "/" + strings.TrimPrefix(reportPath, prefix)
		result, err := h.tasks.oss.GetObject(r.Context(), resultKey)
		if err != nil || len(result) == 0 {
			writeError(w, 409, "persisted submitted result is unavailable; verification required")
			return
		}
		// Store the exact room text before deriving its delivery digest and transaction.
		// Legacy submissions without a candidate still recover the original report.
		if raw := task["task_submission"]; len(raw) != 0 {
			var submission taskSubmission
			if json.Unmarshal(raw, &submission) != nil || submission.ID != submissionID || strings.TrimSpace(submission.Request.Summary) == "" {
				writeError(w, 409, "submitted summary is unavailable or changed")
				return
			}
			_, report := taskSubmissionReport(submission)
			if string(result) != report {
				writeError(w, 409, "submitted report differs from the committed candidate")
				return
			}
			if summary := strings.TrimSpace(submission.Request.Summary); summary != report {
				result = []byte(summary)
				resultKey = path.Dir(key) + "/artifacts/" + fmt.Sprintf("%x", sha256.Sum256(result))
				create, ok := h.tasks.oss.(createIfAbsentWriter)
				if !ok {
					writeError(w, 503, "conditional task storage required")
					return
				}
				// validateCheckpoint verifies the stored bytes even when another claim created them.
				if err := create.PutObjectIfNoneMatchStrict(r.Context(), resultKey, result); err != nil && !errors.Is(err, oss.ErrPreconditionFailed) {
					writeError(w, 503, "submission summary unavailable")
					return
				}
			}
		}
		cp := taskCheckpoint{Version: 1}
		if old != nil {
			cp = *old
			cp.Version++
		}
		sum := sha256.Sum256(result)
		cp.Result = &taskArtifact{Key: resultKey, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(result))}
		txn := sha256.Sum256([]byte(key + "/" + submissionID + "/" + cp.Result.SHA256))
		cp.Delivery, cp.ReplyTxn, cp.ReplyEvent = "pending", "task-reply:"+hex.EncodeToString(txn[:]), ""
		cp.ReplyAttempt = nil
		if r.Header.Get("X-AgentTeams-Reply-Scope") == "device-v1" {
			cp.ReplyAttempt = &matrixReplyAttempt{State: "ready"}
		}
		if err := h.validateCheckpoint(r.Context(), key, old, &cp); err != nil {
			writeError(w, 409, err.Error())
			return
		}
		execution.Checkpoint = &cp
		savedResult = string(result)
	}
	// Commit the handoff release with the validated Matrix acknowledgement.
	// A crash before projection is recovered by the normal notification scan.
	releaseHandoff := false
	if cp := execution.Checkpoint; status == "completed" && input.Action == "checkpoint" && cp != nil && cp.Delivery == "delivered" {
		var receipt taskHandoff
		var submission string
		if json.Unmarshal(task["task_handoff"], &receipt) == nil && receipt.AwaitingReply {
			if json.Unmarshal(task["submission_id"], &submission) != nil || submission == "" || receipt.SubmissionID != submission || !strings.HasPrefix(cp.ReplyEvent, "$") || len(cp.ReplyEvent) < 2 {
				writeError(w, 409, "handoff requires the current submission and Matrix reply event")
				return
			}
			receipt.AwaitingReply = false
			task["task_handoff"], _ = json.Marshal(receipt)
			releaseHandoff = true
		}
	}
	task["execution"], _ = json.Marshal(execution)
	body, _ := json.Marshal(task)
	var committedETag string
	if h.recoveryCutover() {
		// the recovery cutover: the commit CASes against the backend version token — the file
		// backend performs the same strict If-Match write the legacy path did;
		// the r1 backend commits through the service's meta CAS.
		newVersion, cerr := h.deps.TaskStateBackend.CommitTaskMeta(r.Context(), key, body, version)
		if errors.Is(cerr, ErrTaskVersionConflict) {
			writeMetaConflict(w)
			return
		}
		if cerr != nil {
			writeError(w, 503, "execution commit failed")
			return
		}
		committedETag = newVersion
	} else {
		strict, ok := h.tasks.oss.(conditionalWriter)
		if !ok {
			writeError(w, 503, "strict conditional storage required")
			return
		}
		if err := strict.PutObjectIfMatchStrict(r.Context(), key, body, contentETag(data)); err != nil {
			if errors.Is(err, oss.ErrPreconditionFailed) {
				writeMetaConflict(w)
			} else {
				writeError(w, 503, "execution commit failed")
			}
			return
		}
		committedETag = contentETag(body)
	}
	if releaseHandoff {
		var child map[string]any
		if json.Unmarshal(body, &child) == nil {
			h.tasks.syncTaskHandoff(r.Context(), key, child)
		}
	}
	if admission == "claim" && !handoffClaimStillOpen(w, r, h.tasks.oss, name, start) {
		return
	}
	w.Header().Set("ETag", committedETag)
	httputil.WriteJSON(w, 200, map[string]any{"task": task, "execution": execution, "etag": committedETag, "spec": string(spec), "saved_result": savedResult})
}

func (h *TaskHandler) validateExecutionCommit(w http.ResponseWriter, r *http.Request, current, body []byte) bool {
	old, had := rawJSONField(current, "execution")
	next, has := rawJSONField(body, "execution")
	if had != has || (had && !sameJSONValue(old, next)) {
		writeError(w, 403, "execution record is owned by the execution endpoint")
		return false
	}
	caller := authpkg.CallerFromContext(r.Context())
	if !had || caller == nil || caller.Role != authpkg.RoleWorker {
		return true
	}
	var execution taskExecution
	var task map[string]json.RawMessage
	if h.recovery == nil || json.Unmarshal(old, &execution) != nil || json.Unmarshal(current, &task) != nil || !h.recovery.owns(r.Context(), caller, task) {
		writeError(w, 403, "task execution ownership unavailable")
		return false
	}
	instance, _, err := h.recovery.resolveInstance(r.Context(), caller, nil)
	if err != nil || instance != execution.InstanceID || execution.ProcessID != r.Header.Get("X-AgentTeams-Process-ID") || execution.State != "active" {
		writeError(w, 409, "execution changed or requires operation verification")
		return false
	}
	return true
}

func (h *TaskRecoveryHandler) recoveryOwners(ctx context.Context, caller *authpkg.CallerIdentity) ([]string, error) {
	owners := []string{caller.Username, caller.WorkerName, caller.MatrixUserID}
	if h.deps.Client != nil || h.deps.APIReader != nil {
		// Resolve aliases once. A failed lookup must never shrink the set of
		// executions that a handoff needs to drain.
		worker, err := NewCoordinationHandler(h.deps).worker(ctx, caller.Username)
		if err != nil {
			return nil, errors.New("Worker task identity unavailable")
		}
		owners = append(owners, worker.Name, worker.Spec.EffectiveWorkerName(worker.Name), worker.Status.MatrixUserID)
	}
	return owners, nil
}

func (h *TaskRecoveryHandler) RequestSubmissionCheck(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	caller := authpkg.CallerFromContext(ctx)
	if !recoveryCaller(caller) || caller.Role != authpkg.RoleTeamLeader || (caller.ServiceAccountNamespace != "" && caller.ServiceAccountNamespace != h.deps.Namespace) {
		writeError(w, 403, "team leader required")
		return
	}
	var expected leaderTaskCheck
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&expected) != nil || !isSafeTaskID(expected.TaskID) {
		writeError(w, 400, "invalid check")
		return
	}
	if _, _, err := h.resolveInstance(ctx, caller, nil); err != nil {
		writeError(w, 503, "leader unavailable")
		return
	}
	key, _, ok := h.tasks.resolveTaskMetaCommitKey(w, r, expected.TaskID)
	if !ok {
		return
	}
	owners, err := h.recoveryOwners(ctx, caller)
	if err != nil {
		writeError(w, 503, "leader unavailable")
		return
	}
	data, version, err := h.tasks.readTaskVersioned(ctx, key)
	var task map[string]json.RawMessage
	if err != nil || json.Unmarshal(data, &task) != nil {
		writeError(w, 503, "task unavailable")
		return
	}
	if !taskAssignedTo(task, owners...) {
		if current := h.leaderCheck(ctx, key, task, owners); current != nil && *current == expected {
			var intents map[string]taskNotificationIntent
			if json.Unmarshal(task["task_notifications"], &intents) != nil || !h.tasks.checkPendingSubmission(ctx, key, data, version, task, intents, current) {
				writeError(w, 409, "task changed or check unavailable")
				return
			}
		}
	}
	// A duplicate or retired generation has no work left.
	httputil.WriteJSON(w, 200, map[string]bool{"ok": true})
}
