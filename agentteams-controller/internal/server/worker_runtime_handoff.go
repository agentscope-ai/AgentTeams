package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func writeHandoffConflict(w http.ResponseWriter, worker string, op *service.WorkerHandoff, reason string) {
	httputil.WriteJSON(w, http.StatusConflict, map[string]string{
		"message": fmt.Sprintf("%s (request=%s phase=%s target=%s). Check with agt worker runtime-status --name %s",
			reason, op.ID, op.Phase, op.TargetRuntime, worker),
		"request_id": op.ID, "phase": op.Phase, "target_runtime": op.TargetRuntime,
	})
}

// RuntimeHandoff records and reads the preflight shared by operator clients.
// Readback works when the source is offline, including after Controller restart.
func (h *WorkerMatrixHandler) RuntimeHandoff(w http.ResponseWriter, r *http.Request) {
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil || (caller.Role != authpkg.RoleAdmin && caller.Role != authpkg.RoleManager) {
		writeError(w, 403, "Worker runtime changes require Manager or platform Admin")
		return
	}
	if caller.ServiceAccountNamespace != "" && caller.ServiceAccountNamespace != h.deps.Namespace {
		writeError(w, 403, "operator belongs to another Controller namespace")
		return
	}
	reader := h.deps.APIReader
	if reader == nil {
		reader = h.deps.Client
	}
	var worker v1beta1.Worker
	if err := reader.Get(r.Context(), client.ObjectKey{Namespace: h.deps.Namespace, Name: r.PathValue("name")}, &worker); err != nil {
		writeK8sError(w, "get worker", err)
		return
	}
	if h.deps.OSS == nil {
		writeError(w, 503, "Worker state storage unavailable")
		return
	}
	name := worker.Spec.EffectiveWorkerName(worker.Name)
	store := service.WorkerRuntimeStore{Storage: h.deps.OSS}
	respond := func(state *service.WorkerRuntimeState, etag string, err error) {
		if err != nil {
			h.writeError(w, err)
			return
		}
		if etag != "" {
			w.Header().Set("ETag", `"`+etag+`"`)
		}
		status := service.WorkerRuntimeStatus{WorkerRuntimeState: *state}
		if r.Method == http.MethodGet {
			status.TargetFailure = h.handoffTargetFailure(r.Context(), worker.Name, state.Handoff)
		}
		if state.Handoff != nil {
			// Project the public fields without changing persisted state, ETags or retry identity.
			op := *state.Handoff
			op.TargetRuntime, op.TargetSubscription = v1beta1.RuntimeFields(op.TargetRuntime)
			status.Handoff = &op
		}
		httputil.WriteJSON(w, http.StatusOK, status)
	}
	if r.Method == http.MethodGet {
		respond(store.Load(r.Context(), name))
		return
	}
	var input struct {
		NativeModel  string `json:"nativeModel,omitempty"`
		NativeEffort string `json:"nativeEffort,omitempty"`
		RequestID    string `json:"request_id"`
		Target       string `json:"target_runtime"`
		Subscription string `json:"target_subscription,omitempty"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF {
		writeError(w, 400, "one handoff request with request_id and target_runtime required")
		return
	}
	create, match := r.Header.Get("If-None-Match"), r.Header.Get("If-Match")
	if create == "" && match == "" {
		writeError(w, 428, "read the current handoff before starting preflight")
		return
	}
	expected := strings.Trim(match, `"`)
	condition, err := hex.DecodeString(expected)
	if (create != "" && (create != "*" || match != "")) || (create == "" && (err != nil || len(condition) != 16)) {
		writeError(w, 400, "use one exact ETag or create-if-absent condition")
		return
	}
	input.Target, err = v1beta1.ResolveProfile(input.Target, input.Subscription)
	if err != nil || !service.ValidWorkerHandoffRequest(input.RequestID, input.Target) {
		writeError(w, 400, "valid request ID and supported target Harness required")
		return
	}
	if !validateNativeSelection(w, input.Target, input.NativeModel, input.NativeEffort) {
		return
	}
	if worker.Annotations[v1beta1.AnnotationPromptSource] == v1beta1.PromptSourceWorkspace && !backend.SupportsWorkspacePrompt(input.Target) {
		writeError(w, http.StatusConflict, "target Harness does not support the workspace prompt")
		return
	}
	setAnnotation := func(value string) error {
		wake := strings.HasPrefix(value, "request:") && worker.Spec.DesiredState() != "Running"
		if worker.Annotations[service.WorkerRuntimeHandoffAnnotation] == value && !wake {
			return nil
		}
		before := worker.DeepCopy()
		if worker.Annotations == nil {
			worker.Annotations = make(map[string]string)
		}
		worker.Annotations[service.WorkerRuntimeHandoffAnnotation] = value
		if wake {
			running := "Running"
			worker.Spec.State = &running
		}
		return h.deps.Client.Patch(r.Context(), &worker, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	}
	enroll := func() bool {
		if worker.Annotations[service.WorkerRuntimeHandoffAnnotation] != "" {
			return true
		}
		if err := setAnnotation("true"); err != nil {
			writeK8sError(w, "enable Worker handoff reconciliation", err)
			return false
		}
		return true
	}
	respondToOperation := func(state *service.WorkerRuntimeState, etag string, err error) {
		if err == nil && state.Handoff != nil && state.Handoff.Phase != "completed" {
			// The enrollment watch may run before this storage commit. Signal
			// the durable operation so an idle Worker need not wait to poll.
			if signalErr := setAnnotation("request:" + state.Handoff.ID); signalErr != nil {
				log.FromContext(r.Context()).Error(signalErr, "could not notify Worker reconciler of durable handoff", "worker", worker.Name)
				writeK8sError(w, "start Worker runtime handoff", signalErr)
				return
			}
		}
		respond(state, etag, err)
	}
	current, currentETag, err := store.Load(r.Context(), name)
	if err != nil {
		h.writeError(w, err)
		return
	}
	// Freeze the install default before stopping the source. Retries must use
	// the original choice even after a Controller restart or a spec change.
	selection := service.HandoffSelection{NativeModel: input.NativeModel, NativeEffort: input.NativeEffort}
	if op := current.Handoff; op != nil && op.ID == input.RequestID {
		selection.GatewayModel = op.GatewayModel
	}
	if op := current.Handoff; op != nil && (op.Phase != "completed" || op.ID == input.RequestID) {
		if op.ID != input.RequestID || op.TargetRuntime != input.Target || op.HandoffSelection != selection {
			if op.ID == input.RequestID || h.handoffTargetFailure(r.Context(), worker.Name, op) == "" {
				reason := "another handoff is already in progress"
				if op.ID == input.RequestID {
					reason = "handoff request ID already used with different settings"
				}
				writeHandoffConflict(w, worker.Name, op, reason)
				return
			}
		} else {
			if !enroll() {
				return
			}
			// A lost response may be retried after the source went offline.
			respondToOperation(store.ResumeStop(r.Context(), name))
			return
		}
	}
	if !worker.Spec.DesiredContainerMan() || (worker.Spec.DeployMode != nil && *worker.Spec.DeployMode == v1beta1.DeployModeEdge) {
		writeError(w, 409, "preflight requires a managed Worker")
		return
	}
	matrix, _, err := h.store.Load(r.Context(), name)
	if err != nil {
		h.writeError(w, err)
		return
	}
	wb, err := h.recovery.workerBackend(r.Context(), &worker)
	if err != nil {
		writeError(w, 503, "source backend unavailable")
		return
	}
	actual, err := wb.Status(r.Context(), worker.Name)
	if errors.Is(err, backend.ErrNotFound) {
		actual, err = &backend.WorkerResult{Status: backend.StatusNotFound}, nil
	}
	if err != nil || actual == nil {
		writeError(w, 503, "current Worker status unavailable")
		return
	}
	absent := actual.Status == backend.StatusNotFound
	runtime := actual.Runtime
	if absent {
		runtime = worker.Spec.DeploymentRuntime()
	}
	instance := actual.InstanceID
	if op := current.Handoff; op != nil && op.Phase != "completed" {
		if absent || actual.HandoffLabel != op.TargetLabel() || !actual.MatchesRuntime(op.TargetRuntime) || (actual.Status != backend.StatusStopped && actual.Status != backend.StatusFailed) {
			writeHandoffConflict(w, worker.Name, op, "handoff target changed before replacement")
			return
		}
		if instance == "" {
			instance = actual.TerminatedInstanceID
			if instance == "" {
				writeHandoffConflict(w, worker.Name, op, "cannot verify the failed target's start or termination")
				return
			}
		}
	}
	if !absent && (instance == "" || runtime == "" || !backend.ValidProcessRuntime(runtime)) {
		writeError(w, 409, "current Worker backend identity unavailable")
		return
	}
	start := matrix.ActiveStart
	if !absent && (start.InstanceID != wb.Name()+"/"+instance || start.Runtime != service.WorkerHarnessRuntime(runtime) || start.ProcessID == "") {
		if actual.Status != backend.StatusStopped && actual.Status != backend.StatusFailed {
			writeError(w, 409, "the running Worker must register its current source start")
			return
		}
		start = service.WorkerStart{InstanceID: wb.Name() + "/" + instance, Runtime: service.WorkerHarnessRuntime(runtime)}
	}
	if backend.IsSubscription(worker.Spec.DeploymentRuntime()) && !backend.IsSubscription(input.Target) {
		selection.GatewayModel = strings.TrimSpace(h.deps.DefaultModel)
		if selection.GatewayModel == "" {
			writeError(w, 409, "configure a default gateway model before leaving subscription mode")
			return
		}
	}
	if err := h.deps.HandoffMatrix.Validate(r.Context(), &worker, input.Target); err != nil {
		h.writeError(w, err)
		return
	}
	image, err := service.HandoffTargetImage(&worker, wb, runtime, input.Target)
	if err != nil {
		h.writeError(w, err)
		return
	}
	if _, err := backend.WorkspacePromptTargetImage(r.Context(), wb, &worker, input.Target, image); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if absent {
		if expected != currentETag {
			h.writeError(w, service.ErrWorkerStateConflict)
			return
		}
		// With no backend resource to hand off, the Worker CR is the durable
		// start intent. An optimistic patch arbitrates concurrent selections.
		before := worker.DeepCopy()
		if runtime != input.Target {
			worker.Spec.Image = ""
		}
		selection.Apply(&worker, input.Target)
		running := "Running"
		worker.Spec.State = &running
		if err := h.deps.Client.Patch(r.Context(), &worker, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			writeK8sError(w, "start Worker with selected runtime", err)
			return
		}
		respond(current, currentETag, nil)
		return
	}
	if !enroll() {
		return
	}
	respondToOperation(store.PreflightWithSelection(r.Context(), name, input.RequestID, input.Target, image, start, expected, selection))
}

func (h *WorkerMatrixHandler) handoffTargetFailure(ctx context.Context, name string, op *service.WorkerHandoff) string {
	if op == nil || (op.Phase != "creating" && op.Phase != "recovering") || h.deps.Backend == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	backendName, _, _ := strings.Cut(op.Source.InstanceID, "/")
	wb, err := h.deps.Backend.GetWorkerBackend(ctx, backendName)
	if err != nil {
		return ""
	}
	status, err := wb.Status(ctx, name)
	if err != nil || status == nil || status.HandoffLabel != op.TargetLabel() || !status.MatchesRuntime(op.TargetRuntime) {
		return ""
	}
	switch status.Status {
	case backend.StatusStopped, backend.StatusFailed:
		if status.Message != "" {
			return status.Message
		}
		return "Target Worker is " + string(status.Status) + "."
	}
	return ""
}

// SelfHandoff exposes the registered target to its startup supervisor.
func (h *WorkerMatrixHandler) SelfHandoff(w http.ResponseWriter, r *http.Request) {
	name, instance, runtime, _, ok := h.identity(w, r)
	if !ok {
		return
	}
	state, etag, err := (service.WorkerRuntimeStore{Storage: h.deps.OSS}).SyncRegisteredStart(r.Context(), name, instance, runtime)
	if err != nil {
		h.writeError(w, err)
		return
	}
	if etag != "" {
		w.Header().Set("ETag", `"`+etag+`"`)
	}
	httputil.WriteJSON(w, http.StatusOK, state)
}

func executionHandoff(ctx context.Context, store oss.StorageClient, name string, start service.WorkerStart) (*service.WorkerHandoff, error) {
	state, _, err := (service.WorkerRuntimeStore{Storage: store}).Load(ctx, name)
	if err != nil {
		return nil, err
	}
	if state.Handoff == nil || state.Handoff.Phase == "completed" {
		if state.ActiveStart != nil && *state.ActiveStart != start {
			return nil, fmt.Errorf("%w: register this actual Worker start before execution", service.ErrWorkerStateConflict)
		}
		return nil, nil
	}
	if op := state.Handoff; op != nil && op.Phase == "recovering" && op.Target != nil && *op.Target == start {
		// The backend and native-consumption registration both confirmed this
		// replacement. It uses the normal task and message claim path.
		return nil, nil
	}
	return state.Handoff, nil
}

func checkHandoffExecution(op *service.WorkerHandoff, start service.WorkerStart, action string) error {
	if op == nil || (op.Source == start && op.Phase == "stopping" && action != "claim") {
		return nil
	}
	return fmt.Errorf("Worker handoff %s is in progress; execution admission is closed", op.ID)
}

func writeHandoffAdmissionError(w http.ResponseWriter, err error) {
	if errors.Is(err, service.ErrWorkerStateConflict) {
		writeError(w, 409, err.Error())
		return
	}
	writeError(w, 503, "Worker handoff state unavailable")
}

// Recheck after the per-execution CAS. A claim whose write straddled preflight
// must never return permission to start a native turn.
func handoffClaimStillOpen(w http.ResponseWriter, r *http.Request, store oss.StorageClient, name string, start service.WorkerStart) bool {
	op, err := executionHandoff(r.Context(), store, name, start)
	if err != nil {
		writeHandoffAdmissionError(w, err)
		return false
	}
	if op != nil {
		writeError(w, 409, "Worker handoff is in progress; new execution is closed")
		return false
	}
	return true
}
