package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/observability"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// reconcileManagerContainer ensures the manager container/pod matches the desired
// lifecycle state (Running/Sleeping/Stopped). Idempotent: checks actual backend
// state before acting.
func (r *ManagerReconciler) reconcileManagerContainer(ctx context.Context, s *managerScope) (reconcile.Result, error) {
	if s.provResult == nil {
		return reconcile.Result{}, nil
	}

	m := s.manager
	desired := m.Spec.DesiredState()

	switch desired {
	case "Stopped":
		return r.ensureManagerContainerAbsent(ctx, s, true)
	case "Sleeping":
		return r.ensureManagerContainerAbsent(ctx, s, false)
	default:
		return r.ensureManagerContainerPresent(ctx, s)
	}
}

// ensureManagerContainerPresent ensures the manager container is running. If the
// container does not exist or was deleted, it is (re)created. Pod-affecting
// drift is detected from Manager.status.specHash; sandbox annotations are only
// consulted as a migration fallback when status.specHash is empty.
func (r *ManagerReconciler) ensureManagerContainerPresent(ctx context.Context, s *managerScope) (reconcile.Result, error) {
	m := s.manager
	wb := r.managerBackend(ctx)
	if wb == nil {
		log.FromContext(ctx).Info("no worker backend available, manager needs manual start")
		return reconcile.Result{}, nil
	}

	logger := log.FromContext(ctx)
	containerName := r.managerContainerName(m.Name)
	result, err := wb.Status(ctx, containerName)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("query container status: %w", err)
	}

	if result == nil {
		return reconcile.Result{}, fmt.Errorf("query container status: empty result")
	}

	desiredHash := r.managerContainerHash(m, wb)
	specChanged := r.managerSpecChanged(m, wb, desiredHash)
	removeForReplacement := func() error {
		runtime := resolveManagerRuntime(m.Spec.DeploymentRuntime(), r.DefaultRuntime)
		if _, err := backend.WorkspacePromptTargetImage(ctx, wb, m, runtime, m.Spec.Image); err != nil {
			return err
		}
		err := wb.Delete(ctx, containerName)
		if errors.Is(err, backend.ErrNotFound) {
			return nil
		}
		return err
	}

	switch result.Status {
	case backend.StatusRunning, backend.StatusStarting, backend.StatusReady:
		if result.Status == backend.StatusStarting {
			m.Status.Ready = false
		}
		if !managerRuntimeStale(m.Status.SpecHash, specChanged, false) {
			m.Status.SpecHash = desiredHash
			return reconcile.Result{}, nil
		}
		logger.Info("manager pod-spec hash drift, recreating container",
			"currentSpecHash", m.Status.SpecHash,
			"desiredSpecHash", desiredHash)
		if err := removeForReplacement(); err != nil {
			return reconcile.Result{}, fmt.Errorf("replace container: %w", err)
		}
		// Delete may only schedule termination. Keep the old spec hash until a
		// subsequent Status observes absence; never overlap Harness consumers.
		m.Status.Ready = false
		return reconcile.Result{RequeueAfter: reconcileRetryDelay}, nil

	case backend.StatusStopped:
		m.Status.Ready = false
		stale := managerRuntimeStale(m.Status.SpecHash, specChanged, true)
		if !stale {
			switch wb.Name() {
			case "docker", "sandbox":
				if err := wb.Start(ctx, containerName); err != nil {
					return reconcile.Result{}, fmt.Errorf("start container: %w", err)
				}
				m.Status.SpecHash = desiredHash
				return reconcile.Result{}, nil
			}
		}
		logger.Info("manager stopped runtime is stale or cannot resume, recreating",
			"currentSpecHash", m.Status.SpecHash,
			"desiredSpecHash", desiredHash,
			"backend", wb.Name())
		if err := removeForReplacement(); err != nil {
			return reconcile.Result{}, fmt.Errorf("delete stale container: %w", err)
		}
		return reconcile.Result{RequeueAfter: reconcileRetryDelay}, nil

	case backend.StatusNotFound:
		return r.createManagerContainer(ctx, s, wb)

	default:
		m.Status.Ready = false
		if wb.Name() == "sandbox" && result.Status == backend.StatusUnknown {
			logger.Info("sandbox manager container in transient state, waiting",
				"status", result.Status,
				"rawStatus", result.RawStatus,
				"message", result.Message)
			return reconcile.Result{RequeueAfter: reconcileRetryDelay}, nil
		}
		logger.Info("container in unexpected state, recreating", "status", result.Status)
		if err := removeForReplacement(); err != nil {
			return reconcile.Result{}, fmt.Errorf("delete container in unknown state: %w", err)
		}
		return reconcile.Result{RequeueAfter: reconcileRetryDelay}, nil
	}
}

// ensureManagerContainerAbsent ensures the manager container is not running.
// If remove is true (Stopped), the container is deleted entirely.
// If remove is false (Sleeping), the container is stopped but kept (Docker)
// or deleted (K8s, which has no stop-without-delete).
func (r *ManagerReconciler) ensureManagerContainerAbsent(ctx context.Context, s *managerScope, remove bool) (reconcile.Result, error) {
	s.manager.Status.Ready = false
	wb := r.managerBackend(ctx)
	if wb == nil {
		return reconcile.Result{}, nil
	}

	containerName := r.managerContainerName(s.manager.Name)
	if remove {
		_ = wb.Stop(ctx, containerName)
		if err := wb.Delete(ctx, containerName); err != nil && !errors.Is(err, backend.ErrNotFound) {
			return reconcile.Result{}, fmt.Errorf("delete container: %w", err)
		}
	} else {
		if err := wb.Stop(ctx, containerName); err != nil && !errors.Is(err, backend.ErrNotFound) {
			return reconcile.Result{}, fmt.Errorf("stop container: %w", err)
		}
	}

	return reconcile.Result{}, nil
}

// createManagerContainer builds and issues a backend Create request for the manager.
// ErrConflict (container already exists) is treated as success for idempotency.
func (r *ManagerReconciler) createManagerContainer(ctx context.Context, s *managerScope, wb backend.WorkerBackend) (reconcile.Result, error) {
	m := s.manager
	m.Status.Ready = false
	logger := log.FromContext(ctx)

	effectiveSpec := m.Spec
	effectiveSpec.Runtime = resolveManagerRuntime(m.Spec.Runtime, r.DefaultRuntime)
	image, err := backend.WorkspacePromptTargetImage(ctx, wb, m, effectiveSpec.DeploymentRuntime(), effectiveSpec.Image)
	if err != nil {
		return reconcile.Result{}, err
	}

	prov := s.provResult
	if prov.MatrixToken == "" {
		refreshResult, err := r.Provisioner.RefreshManagerCredentials(ctx, m.Name)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("refresh credentials for container: %w", err)
		}
		prov = &service.ManagerProvisionResult{
			MatrixUserID:   m.Status.MatrixUserID,
			MatrixToken:    refreshResult.MatrixToken,
			RoomID:         m.Status.RoomID,
			GatewayKey:     refreshResult.GatewayKey,
			MinIOPassword:  refreshResult.MinIOPassword,
			MatrixPassword: refreshResult.MatrixPassword,
		}
	}

	managerEnv := r.EnvBuilder.BuildManager(m.Name, prov, effectiveSpec)
	if s.modelProviderInfo != nil && s.modelProviderInfo.IntranetURL != "" {
		managerEnv["AGENTTEAMS_AI_GATEWAY_URL"] = s.modelProviderInfo.IntranetURL
	}
	if r.ObservabilityReader != nil && observability.SupportsRuntime(effectiveSpec.DeploymentRuntime()) {
		config, _, err := observability.Read(ctx, r.ObservabilityReader, m.Namespace)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("read Manager observability configuration: %w", err)
		}
		for key, value := range observability.WorkerEnv(config) {
			managerEnv[key] = value
		}
	}
	mergeUserEnv(managerEnv, m.Spec.Env, logger, "manager/"+m.Name)
	containerName := r.managerContainerName(m.Name)
	saName := r.ResourcePrefix.SAName(authpkg.RoleManager, m.Name)
	resources := mergeBackendResourceRequirements(r.ManagerResources, agentResourcesToBackend(m.Spec.Resources))
	// Pod labels are layered low-to-high: CR metadata.labels, CR
	// spec.labels, then controller-forced system labels. The last layer
	// wins on collision so a user-supplied `agentteams.io/controller` (or
	// any other reserved key) cannot spoof the controller identity.
	createReq := backend.CreateRequest{
		Name:               m.Name,
		ContainerName:      containerName,
		Image:              image,
		Runtime:            effectiveSpec.Runtime,
		Subscription:       m.Spec.Subscription,
		RuntimeFallback:    r.DefaultRuntime,
		Env:                managerEnv,
		ServiceAccountName: saName,
		AuthExpirationSeconds: backend.NormalizeAuthTokenExpirationSeconds(
			r.AuthTokenExpirationSeconds,
		),
		Resources: resources,
		Labels: mergeLabels(
			m.ObjectMeta.Labels,
			m.Spec.Labels,
			map[string]string{
				"app":                   r.ResourcePrefix.ManagerAppLabel(),
				v1beta1.LabelManager:    m.Name,
				v1beta1.LabelRole:       "manager",
				v1beta1.LabelRuntime:    effectiveSpec.Runtime,
				v1beta1.LabelController: r.ControllerName,
			},
		),
		Owner: m,
	}
	if wb.Name() != "k8s" {
		createReq.Runtime, createReq.Subscription = effectiveSpec.DeploymentRuntime(), ""
		createReq.Labels[v1beta1.LabelRuntime] = createReq.Runtime
		token, err := r.Provisioner.RequestManagerSAToken(ctx, m.Name)
		if err != nil {
			logger.Error(err, "SA token request failed (non-fatal, manager auth will fail)")
		}
		createReq.AuthToken = token
		if wb.Name() == "docker" {
			createReq.AuthTokenFile = backend.DefaultAuthTokenFile
		}
	}

	r.applyEmbeddedConfig(&createReq, wb)

	if _, err := wb.Create(ctx, createReq); err != nil {
		if errors.Is(err, backend.ErrConflict) {
			m.Status.SpecHash = r.managerContainerHash(m, wb)
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, fmt.Errorf("create container: %w", err)
	}

	m.Status.SpecHash = r.managerContainerHash(m, wb)
	return reconcile.Result{}, nil
}

// applyEmbeddedConfig injects Docker-mode host volume mounts, port mapping,
// restart policy, and extra env into the CreateRequest when running in embedded mode.
func (r *ManagerReconciler) applyEmbeddedConfig(req *backend.CreateRequest, wb backend.WorkerBackend) {
	if wb.Name() != "docker" || r.EmbeddedConfig == nil {
		return
	}

	if r.EmbeddedConfig.WorkspaceDir != "" {
		req.Volumes = append(req.Volumes, backend.VolumeMount{
			HostPath:      r.EmbeddedConfig.WorkspaceDir,
			ContainerPath: "/root/manager-workspace",
		})
	}
	if r.EmbeddedConfig.HostShareDir != "" {
		req.Volumes = append(req.Volumes, backend.VolumeMount{
			HostPath:      r.EmbeddedConfig.HostShareDir,
			ContainerPath: "/host-share",
		})
	}

	req.RestartPolicy = "unless-stopped"

	consoleHostPort := r.EmbeddedConfig.ManagerConsolePort
	if consoleHostPort == "" {
		consoleHostPort = "18888"
	}
	req.Ports = append(req.Ports, backend.PortMapping{
		HostIP:        "127.0.0.1",
		HostPort:      consoleHostPort,
		ContainerPort: "18799",
	})

	for k, v := range r.EmbeddedConfig.ExtraEnv {
		if _, exists := req.Env[k]; !exists {
			req.Env[k] = v
		}
	}
}

// Include the startup configuration scheme so an upgrade replaces a legacy
// Manager once to remove its bootstrap admin password. Rotations keep this hash.
func (r *ManagerReconciler) managerContainerHash(m *v1beta1.Manager, wb backend.WorkerBackend) string {
	spec := m.Spec
	// Codex pins the model and gateway from runtime.yaml for each turn.
	if resolveManagerRuntime(spec.DeploymentRuntime(), r.DefaultRuntime) == backend.RuntimeCodex {
		spec.Model, spec.ModelProvider = "", ""
	}
	return r.managerStartupHash(spec, wb)
}

func (r *ManagerReconciler) managerStartupHash(spec v1beta1.ManagerSpec, wb backend.WorkerBackend) string {
	hash := hashAppliedManagerSpec(spec)
	if wb.Name() == "docker" && r.EmbeddedConfig != nil {
		hash += "-controller-credentials"
	}
	return hash
}

func (r *ManagerReconciler) managerSpecChanged(m *v1beta1.Manager, wb backend.WorkerBackend, desiredHash string) bool {
	if m.Status.SpecHash != "" {
		// Adopt an exact pre-upgrade hash in place, including its credential scheme.
		return m.Status.SpecHash != desiredHash && m.Status.SpecHash != r.managerStartupHash(m.Spec, wb)
	}
	return m.Status.ObservedGeneration > 0 && m.Generation != m.Status.ObservedGeneration
}

func managerRuntimeStale(currentHash string, specChanged bool, missingHashMeansStale bool) bool {
	if currentHash != "" {
		return specChanged
	}
	return specChanged || missingHashMeansStale
}

// Keep the original encoding for comparison with existing status.specHash values.
func hashAppliedManagerSpec(spec v1beta1.ManagerSpec) string {
	// Native selections are read from runtime.yaml on every turn. A Manager
	// changing its own preference must be able to finish the current reply.
	spec.NativeModel, spec.NativeEffort = "", ""
	spec.State = nil // exclude lifecycle state from hash
	buf, err := json.Marshal(spec)
	if err != nil {
		return ""
	}
	h := fnv.New64a()
	_, _ = h.Write(buf)
	return fmt.Sprintf("%x", h.Sum64())
}

// managerBackend returns the WorkerBackend with the container prefix cleared.
// Manager containers use explicit full names (e.g. "agentteams-manager") rather than
// the default worker prefix ("agentteams-worker-"), so we need WithPrefix("") to
// ensure Status/Stop/Delete/Start operate on the correct container/pod name.
func (r *ManagerReconciler) managerBackend(ctx context.Context) backend.WorkerBackend {
	if r.Backend == nil {
		return nil
	}
	wb := r.Backend.DetectWorkerBackend(ctx)
	if wb == nil {
		return nil
	}
	switch b := wb.(type) {
	case *backend.DockerBackend:
		return b.WithPrefix("")
	case *backend.K8sBackend:
		return b.WithPrefix("")
	case *backend.SandboxBackend:
		return b.WithPrefix("")
	default:
		return wb
	}
}
