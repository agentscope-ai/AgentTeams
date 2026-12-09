package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"sync"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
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

	// Externally managed workers (containerManaged=false) are stopped by
	// the user's own process supervisor (systemd, a separate host, ...).
	// The controller must not claim it stopped them: writing
	// Phase=Sleeping and answering 200 would be a lie the reconciler
	// cannot repair, because it deliberately skips container management
	// for these workers (issue #1823).
	if !worker.Spec.DesiredContainerMan() {
		httputil.WriteError(w, http.StatusConflict, "worker is externally managed (containerManaged=false); the controller will not stop its process")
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

	// Restart issues a real stop + start on the configured backend. For an
	// externally managed worker the controller owns no container, so a
	// "restarted" answer would be unconfirmable; refuse before touching
	// the desired state (issue #1823).
	if !worker.Spec.DesiredContainerMan() {
		httputil.WriteError(w, http.StatusConflict, "worker is externally managed (containerManaged=false); the controller cannot restart its process")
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
			httputil.WriteJSON(w, http.StatusOK, WorkerLifecycleResponse{Name: name, Phase: "Restarting"})
			return
		}
		httputil.WriteError(w, http.StatusBadGateway, "restart worker: "+err.Error())
		return
	}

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
// Failure contract: when the worker needs a start and the backend's Start
// call fails, the endpoint answers 502 Bad Gateway with the sanitized start
// error (the same status Restart/RestartManager use for backend start
// failures) and does NOT write Status.Phase="Running" -- the container's
// state is unknown and the declarative spec update leaves recreation to the
// reconciler. Callers that see 502 should treat the worker as not running
// and re-check status (the agt CLI surfaces non-2xx as a command failure;
// the Manager's lifecycle-worker.sh ensure-ready path is declarative and
// does not read this response at all).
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

	// Ensure Ready promises "the worker is (or now is) running". For an
	// externally managed worker the controller neither starts the remote
	// process nor can verify it, so any readiness answer would be a claim
	// it cannot back up (issue #1823). Refuse explicitly instead of
	// acknowledging the request without establishing readiness.
	if !worker.Spec.DesiredContainerMan() {
		httputil.WriteError(w, http.StatusConflict, "worker is externally managed (containerManaged=false); the controller cannot establish or verify container readiness")
		return
	}

	b := h.registry.DetectWorkerBackend(r.Context())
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
		case result.Status == backend.StatusStopped || result.Status == backend.StatusNotFound:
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

		// Directly operate on backend for immediate response
		if b != nil {
			if err := b.Start(r.Context(), name); err != nil {
				// A failed start means the container's state is unknown (it may
				// have been removed, or the daemon rejected the start). Do NOT
				// claim Phase "Running" and do NOT answer 200: the declarative
				// spec update above is still in place, so the reconciler will
				// (re)create the container and report the true phase. Same
				// contract as Restart (502 on a backend start failure).
				log.Printf("[ERROR] ensure-ready start worker %s: %v (reconciler will retry)", name, err)
				h.setReady(name, false)
				httputil.WriteError(w, http.StatusBadGateway, "ensure-ready: start worker failed: "+err.Error())
				return
			}
		}

		h.setReady(name, false)

		// Refresh and update status
		_ = h.k8s.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker)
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
	h.setReady(name, true)
	h.updateWorkerRuntimeReport(name, readWorkerRuntimeReport(r))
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
	AutonomousChecksAvailable bool      `json:"autonomousChecksAvailable"`
	LastActiveAt              string    `json:"lastActiveAt"`
	AgentStatus               string    `json:"agentStatus"`
	RunningTaskCount          *int      `json:"runningTaskCount"`
	LastRunAt                 string    `json:"lastRunAt"`
	LastFinishAt              string    `json:"lastFinishAt"`
	SkillWarnings             *[]string `json:"skillWarnings"`
	SkillHotReload            *bool     `json:"skillHotReload"`
}

func readWorkerRuntimeReport(r *http.Request) workerRuntimeReport {
	var report workerRuntimeReport
	if r.Body != nil {
		// Best effort: a malformed or empty body must not fail the heartbeat.
		_ = json.NewDecoder(r.Body).Decode(&report)
	}
	return report
}

// updateWorkerRuntimeReport persists the runtime-reported fields onto the
// Worker status. Failures are non-fatal: the next heartbeat re-sends them.
func (h *LifecycleHandler) updateWorkerRuntimeReport(name string, report workerRuntimeReport) {
	if !report.AutonomousChecksAvailable && report.LastActiveAt == "" && report.AgentStatus == "" &&
		report.RunningTaskCount == nil && report.LastRunAt == "" && report.LastFinishAt == "" && report.SkillWarnings == nil && report.SkillHotReload == nil {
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
		if report.LastActiveAt != "" && isLastActiveNewer(report.LastActiveAt, worker.Status.LastActiveAt) {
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
			resp.Message = "backend=" + result.Backend + " status=" + string(result.Status)
			if result.Message != "" {
				resp.Message += " message=" + result.Message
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
