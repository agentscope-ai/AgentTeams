package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// LifecycleHandler handles imperative worker lifecycle operations.
type LifecycleHandler struct {
	k8s       client.Client
	registry  *backend.Registry
	namespace string
	// resourcePrefix derives the manager container name (the manager backend
	// is used with an empty prefix, so the name must be fully qualified).
	resourcePrefix authpkg.ResourcePrefix

	readyMu sync.RWMutex
	ready   map[string]bool
}

// NewLifecycleHandler creates the lifecycle handler. resourcePrefix is
// optional (existing callers/tests omit it); an empty value falls back to the
// default prefix used for manager container names.
func NewLifecycleHandler(k8s client.Client, registry *backend.Registry, namespace string, resourcePrefix ...string) *LifecycleHandler {
	prefix := ""
	if len(resourcePrefix) > 0 {
		prefix = resourcePrefix[0]
	}
	return &LifecycleHandler{
		k8s:            k8s,
		registry:       registry,
		namespace:      namespace,
		resourcePrefix: authpkg.ResourcePrefix(prefix).Or(authpkg.DefaultResourcePrefix),
		ready:          make(map[string]bool),
	}
}

func rejectExternalWorker(w http.ResponseWriter, worker *v1beta1.Worker) bool {
	if worker.Spec.DesiredContainerMan() {
		return false
	}
	httputil.WriteError(w, http.StatusConflict, "worker container is externally managed")
	return true
}

// Wake handles POST /api/v1/workers/{name}/wake
func (h *LifecycleHandler) Wake(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required")
		return
	}

	var worker v1beta1.Worker
	if err := h.k8s.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker); err != nil {
		writeK8sError(w, "get worker", err)
		return
	}
	if rejectExternalWorker(w, &worker) {
		return
	}

	// Set desired state in spec (declarative, triggers reconciler)
	running := "Running"
	worker.Spec.State = &running
	if err := h.k8s.Update(r.Context(), &worker); err != nil {
		writeK8sError(w, "update worker spec.state", err)
		return
	}

	// The reconciler must inspect the retained instance before starting it:
	// a sleeping Worker may have a pending Harness/image replacement.

	h.setReady(name, false)

	// Refresh and update status
	_ = h.k8s.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker)
	worker.Status.Phase = "Running"
	worker.Status.Message = ""
	worker.Status.LastWakeAt = time.Now().UTC().Format(time.RFC3339)
	_ = h.k8s.Status().Update(r.Context(), &worker)

	httputil.WriteJSON(w, http.StatusOK, WorkerLifecycleResponse{Name: name, Phase: "Running"})
}

// Sleep handles POST /api/v1/workers/{name}/sleep
func (h *LifecycleHandler) Sleep(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required")
		return
	}

	var worker v1beta1.Worker
	if err := h.k8s.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker); err != nil {
		writeK8sError(w, "get worker", err)
		return
	}
	if rejectExternalWorker(w, &worker) {
		return
	}

	// Set desired state in spec (declarative, triggers reconciler)
	sleeping := "Sleeping"
	worker.Spec.State = &sleeping
	if err := h.k8s.Update(r.Context(), &worker); err != nil {
		writeK8sError(w, "update worker spec.state", err)
		return
	}

	// Directly operate on backend for immediate response
	b := h.registry.DetectWorkerBackend(r.Context())
	if b != nil {
		_ = b.Stop(r.Context(), name)
	}

	h.setReady(name, false)

	// Refresh and update status
	_ = h.k8s.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker)
	worker.Status.Phase = "Sleeping"
	worker.Status.SkillHotReloadSpecHash = ""
	worker.Status.Message = ""
	_ = h.k8s.Status().Update(r.Context(), &worker)

	httputil.WriteJSON(w, http.StatusOK, WorkerLifecycleResponse{Name: name, Phase: "Sleeping"})
}

// Restart handles POST /api/v1/workers/{name}/restart: stop + start the
// worker container so the running process re-reads its config from scratch.
// Declarative state is set to Running first so the reconciler keeps the
// container alive; a missing container reports "Restarting" and the
// reconciler creates it from the CR.
func (h *LifecycleHandler) Restart(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required")
		return
	}

	var worker v1beta1.Worker
	if err := h.k8s.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker); err != nil {
		writeK8sError(w, "get worker", err)
		return
	}
	if rejectExternalWorker(w, &worker) {
		return
	}

	running := "Running"
	worker.Spec.State = &running
	if err := h.k8s.Update(r.Context(), &worker); err != nil {
		writeK8sError(w, "update worker spec.state", err)
		return
	}

	b := h.registry.DetectWorkerBackend(r.Context())
	if b == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "no worker backend available")
		return
	}
	// Stop, then start. Only a missing container (ErrNotFound) is ignored:
	// there is nothing to stop and the start creates the container. Any
	// other stop failure means the old container is (or may still be)
	// running, so a subsequent start 304s "already running" and the whole
	// request would report Running although no restart happened — a lie
	// the reconciler cannot repair, because Running is exactly the desired
	// declarative state. Fail without proceeding to start.
	if err := b.Stop(r.Context(), name); err != nil && !errors.Is(err, backend.ErrNotFound) {
		httputil.WriteError(w, http.StatusBadGateway, "restart worker: stop failed: "+err.Error())
		return
	}
	h.setReady(name, false)
	skillHotReload := false
	h.updateWorkerRuntimeReport(name, workerRuntimeReport{SkillHotReload: &skillHotReload})
	if err := b.Start(r.Context(), name); err != nil {
		if errors.Is(err, backend.ErrNotFound) {
			// The reconciler creates the container on the next pass; a fresh
			// container reads the projection at start, so the marker is consumed.
			h.clearConfigPendingRestart(r.Context(), &worker)
			httputil.WriteJSON(w, http.StatusOK, WorkerLifecycleResponse{Name: name, Phase: "Restarting"})
			return
		}
		httputil.WriteError(w, http.StatusBadGateway, "restart worker: "+err.Error())
		return
	}

	// The restarted container re-reads the runtime projection at start: the
	// config surface's pending-restart marker is now consumed.
	h.clearConfigPendingRestart(r.Context(), &worker)
	_ = h.k8s.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker)
	worker.Status.Phase = "Running"
	worker.Status.Message = ""
	_ = h.k8s.Status().Update(r.Context(), &worker)
	httputil.WriteJSON(w, http.StatusOK, WorkerLifecycleResponse{Name: name, Phase: "Running"})
}

// RestartManager handles POST /api/v1/managers/{name}/restart: stop + start
// the manager container. Manager container names are already fully qualified
// (auth.ResourcePrefix.ManagerPodName), so the shared backend is switched to
// an empty prefix — the same derivation the manager reconciler uses.
func (h *LifecycleHandler) RestartManager(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "manager name is required")
		return
	}

	var mgr v1beta1.Manager
	if err := h.k8s.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &mgr); err != nil {
		writeK8sError(w, "get manager", err)
		return
	}

	running := "Running"
	mgr.Spec.State = &running
	if err := h.k8s.Update(r.Context(), &mgr); err != nil {
		writeK8sError(w, "update manager spec.state", err)
		return
	}

	wb := h.registry.DetectWorkerBackend(r.Context())
	if wb == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "no worker backend available")
		return
	}
	switch b := wb.(type) {
	case *backend.DockerBackend:
		wb = b.WithPrefix("")
	case *backend.K8sBackend:
		wb = b.WithPrefix("")
	}

	containerName := h.resourcePrefix.ManagerPodName(name)
	// Same contract as Restart: only a missing container is ignored.
	if err := wb.Stop(r.Context(), containerName); err != nil && !errors.Is(err, backend.ErrNotFound) {
		httputil.WriteError(w, http.StatusBadGateway, "restart manager: stop failed: "+err.Error())
		return
	}
	if err := wb.Start(r.Context(), containerName); err != nil {
		if errors.Is(err, backend.ErrNotFound) {
			httputil.WriteJSON(w, http.StatusOK, map[string]string{"name": name, "phase": "Restarting"})
			return
		}
		httputil.WriteError(w, http.StatusBadGateway, "restart manager: "+err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]string{"name": name, "phase": "Running"})
}

// EnsureReady handles POST /api/v1/workers/{name}/ensure-ready.
//
// Missing containers return Pending while the reconciler rebuilds them with
// the complete Worker configuration. Other start failures return 502.
func (h *LifecycleHandler) EnsureReady(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required")
		return
	}

	var worker v1beta1.Worker
	if err := h.k8s.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker); err != nil {
		writeK8sError(w, "get worker", err)
		return
	}
	if rejectExternalWorker(w, &worker) {
		return
	}

	b := h.registry.DetectWorkerBackend(r.Context())
	missing := false
	needsStart := worker.Status.Phase == "Stopped" || worker.Status.Phase == "Sleeping"
	// backendRunning gates the "Ready" answer. The CR phase is written asynchronously
	// and the ready map only records the last self-report, so neither notices a
	// container that was stopped or removed afterwards: ask the backend.
	//
	// Detection returning nil means one of two things. With nothing registered
	// there is no backend to ask and the self-report stays the signal. With a
	// backend registered, nil instead means it is configured but unreachable --
	// a missing Docker socket, or a daemon ping that failed or timed out -- so
	// fail closed rather than trusting a possibly stale ready flag.
	backendRunning := b == nil && !h.registry.HasWorkerBackends()
	if worker.Status.Phase == "Running" && b != nil {
		result, err := b.Status(r.Context(), name)
		switch {
		case err != nil || result == nil:
			// Fail closed: an undeterminable backend must not be reported Ready.
			log.Printf("[WARN] ensure-ready status worker %s: %v", name, err)
		case result.Status == backend.StatusRunning:
			backendRunning = true
		case result.Status == backend.StatusNotFound:
			missing = true
			needsStart = true
		case result.Status == backend.StatusStopped:
			log.Printf("[INFO] ensure-ready worker %s: phase Running but backend reports %s, starting", name, result.Status)
			needsStart = true
		}
	}

	if needsStart {
		// Set desired state in spec (declarative)
		running := "Running"
		worker.Spec.State = &running
		if err := h.k8s.Update(r.Context(), &worker); err != nil {
			writeK8sError(w, "update worker spec.state", err)
			return
		}

		h.setReady(name, false)
		if b != nil && !missing {
			err := b.Start(r.Context(), name)
			if errors.Is(err, backend.ErrNotFound) {
				missing = true
			} else if err != nil {
				log.Printf("[ERROR] ensure-ready start worker %s: %v (reconciler will retry)", name, err)
				httputil.WriteError(w, http.StatusBadGateway, "ensure-ready: start worker failed: "+err.Error())
				return
			}
		}
		if missing {
			// The Worker watch also sees status changes when spec.state was already Running.
			worker.Status.LastWakeAt = time.Now().UTC().Format(time.RFC3339)
			worker.Status.Phase = "Pending"
			worker.Status.ContainerState = string(backend.StatusNotFound)
			if err := h.k8s.Status().Update(r.Context(), &worker); err != nil {
				writeK8sError(w, "record missing worker container", err)
				return
			}
			httputil.WriteJSON(w, http.StatusOK, WorkerLifecycleResponse{Name: name, Phase: "Pending"})
			return
		}

		// Refresh and update status
		_ = h.k8s.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker)
		worker.Status.LastWakeAt = time.Now().UTC().Format(time.RFC3339)
		worker.Status.Phase = "Running"
		worker.Status.Message = ""
		_ = h.k8s.Status().Update(r.Context(), &worker)
	}

	phase := worker.Status.Phase
	if phase == "Running" && backendRunning && h.isReady(name) {
		phase = "Ready"
	}

	httputil.WriteJSON(w, http.StatusOK, WorkerLifecycleResponse{Name: name, Phase: phase})
}

// ManagerReady accepts readiness reports from the shared Harness.
func (h *LifecycleHandler) ManagerReady(w http.ResponseWriter, r *http.Request) {
	var manager v1beta1.Manager
	if err := h.k8s.Get(r.Context(), client.ObjectKey{Name: r.PathValue("name"), Namespace: h.namespace}, &manager); err != nil {
		writeK8sError(w, "get manager", err)
		return
	}
	if manager.Spec.DesiredState() != "Running" {
		httputil.WriteError(w, http.StatusConflict, "manager is not expected to run")
		return
	}
	if manager.Status.Ready {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	manager.Status.Ready = true
	if err := h.k8s.Status().Update(r.Context(), &manager); err != nil {
		writeK8sError(w, "report manager ready", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Ready handles POST /api/v1/workers/{name}/ready — worker self-reports readiness.
func (h *LifecycleHandler) Ready(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required")
		return
	}

	// Authorization (self-only for workers) is enforced by RequireAuthz middleware.
	report := readWorkerRuntimeReport(r)
	if report.ProcessID == "" {
		report.ProcessID = r.Header.Get("X-AgentTeams-Process-ID")
	}
	h.setReady(name, true)
	h.updateWorkerRuntimeReport(name, report)
	log.Printf("[READY] Worker %s reported ready", name)
	w.WriteHeader(http.StatusNoContent)
}

// ReportSkillWarnings accepts diagnostics before startup without marking ready.
func (h *LifecycleHandler) ReportSkillWarnings(w http.ResponseWriter, r *http.Request) {
	var report workerRuntimeReport
	if err := json.NewDecoder(r.Body).Decode(&report); err != nil || report.SkillWarnings == nil {
		httputil.WriteError(w, http.StatusBadRequest, "skillWarnings must be an array")
		return
	}
	h.updateWorkerRuntimeReport(r.PathValue("name"), workerRuntimeReport{SkillWarnings: report.SkillWarnings})
	w.WriteHeader(http.StatusNoContent)
}

// workerRuntimeReport is the optional heartbeat payload sent by workers.
// Every field is optional so legacy workers (empty body) keep working.
type workerRuntimeReport struct {
	AutonomousChecksAvailable bool              `json:"autonomousChecksAvailable"`
	LastActiveAt              string            `json:"lastActiveAt"`
	AgentStatus               string            `json:"agentStatus"`
	RunningTaskCount          *int              `json:"runningTaskCount"`
	LastRunAt                 string            `json:"lastRunAt"`
	LastFinishAt              string            `json:"lastFinishAt"`
	SkillWarnings             *[]string         `json:"skillWarnings"`
	SkillHotReload            *bool             `json:"skillHotReload"`
	EnvironmentFingerprint    map[string]string `json:"environmentFingerprint"`
	// MatrixSyncReady is the Harness's Matrix sync readiness for its current
	// process start. A pointer keeps an absent field from clearing a stored
	// value: only an explicit true is persisted.
	MatrixSyncReady *bool `json:"matrixSyncReady"`
	// ProcessID identifies the reporting Harness process so a late report
	// from a previous start cannot be attributed to the current one.
	ProcessID string `json:"processId"`
}

func readWorkerRuntimeReport(r *http.Request) workerRuntimeReport {
	var report workerRuntimeReport
	if r.Body != nil {
		// Best effort: a malformed or empty body must not fail the heartbeat.
		_ = json.NewDecoder(r.Body).Decode(&report)
	}
	return report
}

const maxEnvironmentFingerprintValueLen = 256

var environmentFingerprintKeys = []string{
	"runtime",
	"container_image_sha",
	"bundle_version",
	"sidecar_url",
}

// normalizeEnvironmentFingerprint keeps only the known, bounded fingerprint
// fields; empty or unknown entries are dropped so a heartbeat cannot grow
// worker status without bound.
func normalizeEnvironmentFingerprint(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(environmentFingerprintKeys))
	for _, key := range environmentFingerprintKeys {
		value, ok := in[key]
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if len(value) > maxEnvironmentFingerprintValueLen {
			value = value[:maxEnvironmentFingerprintValueLen]
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sameStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if b[key] != value {
			return false
		}
	}
	return true
}

// updateWorkerRuntimeReport persists the runtime-reported fields onto the
// Worker status. Failures are non-fatal: the next heartbeat re-sends them.
func (h *LifecycleHandler) updateWorkerRuntimeReport(name string, report workerRuntimeReport) {
	fingerprint := normalizeEnvironmentFingerprint(report.EnvironmentFingerprint)
	if !report.AutonomousChecksAvailable && report.LastActiveAt == "" && report.AgentStatus == "" &&
		report.RunningTaskCount == nil && report.LastRunAt == "" && report.LastFinishAt == "" &&
		report.SkillWarnings == nil && report.SkillHotReload == nil && report.EnvironmentFingerprint == nil &&
		report.MatrixSyncReady == nil && report.ProcessID == "" {
		return
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var worker v1beta1.Worker
		if err := h.k8s.Get(context.Background(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker); err != nil {
			return client.IgnoreNotFound(err)
		}
		changed := false
		if report.SkillHotReload != nil {
			hash := ""
			if *report.SkillHotReload {
				hash = worker.Status.SpecHash
			}
			if worker.Status.SkillHotReloadSpecHash != hash {
				worker.Status.SkillHotReloadSpecHash = hash
				changed = true
			}
		}
		if report.AutonomousChecksAvailable {
			now := time.Now().UTC()
			last, _ := time.Parse(time.RFC3339, worker.Status.AutonomousChecksReportedAt)
			if now.Sub(last) >= time.Minute {
				worker.Status.AutonomousChecksReportedAt = now.Format(time.RFC3339)
				changed = true
			}
		}
		if report.SkillWarnings != nil && !slices.Equal(worker.Status.SkillWarnings, *report.SkillWarnings) {
			worker.Status.SkillWarnings = slices.Clone(*report.SkillWarnings)
			changed = true
		}
		if report.LastActiveAt != "" && service.IsLastActiveNewer(report.LastActiveAt, worker.Status.LastActiveAt) {
			worker.Status.LastActiveAt = report.LastActiveAt
			changed = true
		}
		if report.AgentStatus != "" && report.AgentStatus != worker.Status.AgentStatus {
			worker.Status.AgentStatus = report.AgentStatus
			changed = true
		}
		if report.RunningTaskCount != nil &&
			(worker.Status.RunningTaskCount == nil || *report.RunningTaskCount != *worker.Status.RunningTaskCount) {
			count := *report.RunningTaskCount
			worker.Status.RunningTaskCount = &count
			changed = true
		}
		if report.LastRunAt != "" && report.LastRunAt != worker.Status.LastRunAt {
			worker.Status.LastRunAt = report.LastRunAt
			changed = true
		}
		if report.LastFinishAt != "" && report.LastFinishAt != worker.Status.LastFinishAt {
			worker.Status.LastFinishAt = report.LastFinishAt
			changed = true
		}
		// Matrix sync readiness is per process start and only ever set true: a
		// stale report cannot clear a newer start's readiness, and the dispatch
		// gate re-checks the process fence before trusting it.
		if report.MatrixSyncReady != nil && *report.MatrixSyncReady &&
			(!worker.Status.MatrixSyncReady || report.ProcessID != worker.Status.MatrixSyncReadyProcessID) {
			worker.Status.MatrixSyncReady = true
			worker.Status.MatrixSyncReadyAt = time.Now().UTC().Format(time.RFC3339)
			worker.Status.MatrixSyncReadyProcessID = report.ProcessID
			changed = true
		}
		if fingerprint != nil && !sameStringMap(worker.Status.EnvironmentFingerprint, fingerprint) {
			worker.Status.EnvironmentFingerprint = fingerprint
			changed = true
		}
		if !changed {
			return nil
		}
		return h.k8s.Status().Update(context.Background(), &worker)
	})
	if err != nil {
		log.Printf("[READY] worker %s runtime report persist failed (non-fatal): %v", name, err)
	}
}

// GetWorkerRuntimeStatus handles GET /api/v1/workers/{name}/status — aggregates CR + backend state.
func (h *LifecycleHandler) GetWorkerRuntimeStatus(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required")
		return
	}

	var worker v1beta1.Worker
	if err := h.k8s.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker); err != nil {
		writeK8sError(w, "get worker", err)
		return
	}

	resp := workerToResponse(&worker)

	if team, member, ok, terr := findTeamMember(r.Context(), h.k8s, h.namespace, name); terr != nil {
		writeK8sError(w, "get worker team membership", terr)
		return
	} else if ok {
		applyTeamMember(&resp, team, member, worker.Spec.LlmHeartbeatEnabled)
	}

	b := h.registry.DetectWorkerBackend(r.Context())
	if b != nil {
		result, err := b.Status(r.Context(), name)
		if err == nil && result != nil {
			// A live backend observation (e.g. not_found) cannot explain why
			// the current generation is being retried.
			if !resp.Retrying || resp.Message == "" {
				resp.Message = "backend=" + result.Backend + " status=" + string(result.Status)
				if result.Message != "" {
					resp.Message += " message=" + result.Message
				}
			}
			resp.ContainerState = string(result.Status)
			if result.Status == backend.StatusRunning && h.isReady(name) {
				resp.Phase = "Ready"
			} else if result.Status == backend.StatusStopped && (resp.Phase == "Running" || resp.Phase == "Ready") {
				resp.Phase = "Stopped"
			}
		}
	}

	httputil.WriteJSON(w, http.StatusOK, resp)
}

// --- readiness helpers ---

func (h *LifecycleHandler) setReady(name string, ready bool) {
	h.readyMu.Lock()
	defer h.readyMu.Unlock()
	if ready {
		h.ready[name] = true
	} else {
		delete(h.ready, name)
	}
}

func (h *LifecycleHandler) isReady(name string) bool {
	h.readyMu.RLock()
	defer h.readyMu.RUnlock()
	return h.ready[name]
}

func writeBackendError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, backend.ErrNotFound):
		httputil.WriteError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, backend.ErrConflict):
		httputil.WriteError(w, http.StatusConflict, err.Error())
	default:
		httputil.WriteError(w, http.StatusInternalServerError, err.Error())
	}
}

// clearConfigPendingRestart removes the member-config pending-restart marker
// after the container was restarted (or is about to be recreated by the
// reconciler): the runtime re-reads runtime.yaml at container start, so the
// recorded applies=restart keys are consumed by this restart.
func (h *LifecycleHandler) clearConfigPendingRestart(ctx context.Context, worker *v1beta1.Worker) {
	if worker == nil {
		return
	}
	// The worker reconcile runs concurrently with the restart, so re-read under
	// RetryOnConflict instead of writing the pre-restart object back.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current v1beta1.Worker
		if err := h.k8s.Get(ctx, client.ObjectKey{Name: worker.Name, Namespace: h.namespace}, &current); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		annotations := current.GetAnnotations()
		if _, ok := annotations[v1beta1.AnnotationConfigPendingRestart]; !ok {
			return nil
		}
		delete(annotations, v1beta1.AnnotationConfigPendingRestart)
		current.SetAnnotations(annotations)
		return h.k8s.Update(ctx, &current)
	})
	if err != nil {
		// The restart itself succeeded; a stale marker only re-surfaces the
		// restart hint on the next config read, so this must not fail the call.
		log.Printf("clear config pending-restart marker for worker %s: %v", worker.Name, err)
	}
}
