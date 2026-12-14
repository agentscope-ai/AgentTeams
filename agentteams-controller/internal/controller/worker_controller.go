package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/secureenv"
	"hash/fnv"
	"sort"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/metrics"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/dynamic"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	finalizerName         = "agentteams.io/cleanup"
	reconcileInterval     = 5 * time.Minute
	edgeReconcileInterval = 1 * time.Minute
	edgeHeartbeatTimeout  = 2 * time.Minute
	reconcileRetryDelay   = 30 * time.Second
	// dockerWorkerPresenceRecheck bounds how long a running Docker-managed
	// Worker can stay "Running" after its container disappears. The periodic
	// reconcileInterval is the safety net; this shorter bound lets the
	// StatusNotFound branch rebuild an out-of-band deleted container sooner
	// than the token refresh cadence.
	dockerWorkerPresenceRecheck = 90 * time.Second
	// appServiceNotReadyRequeue is the short backoff used while the
	// controller's Matrix AppService token has not been registered/verified
	// with the homeserver yet (transient startup race, M_UNKNOWN_TOKEN).
	appServiceNotReadyRequeue = 5 * time.Second
)

// WorkerReconciler reconciles standalone Worker resources. Team members are
// owned by Team CRs and are reconciled by TeamReconciler through the shared
// member_reconcile helpers, not by WorkerReconciler.
type WorkerReconciler struct {
	ManagerLocalpart string
	client.Client
	ObservabilityReader     client.Reader
	RuntimeStore            *service.WorkerRuntimeStore
	HandoffMatrix           service.WorkerHandoffMatrix
	MigrateWorkspacePrompts bool

	Provisioner                 service.WorkerProvisioner
	Deployer                    service.WorkerDeployer
	Backend                     *backend.Registry
	EnvBuilder                  service.WorkerEnvBuilderI
	ResourcePrefix              auth.ResourcePrefix         // tenant prefix used to derive SA names
	ManagerConfig               *service.ManagerConfigStore // nil in incluster mode
	GatewayClient               gateway.Client              // gateway client for modelProvider resolution
	DynamicClient               dynamic.Interface
	RemoteDynamicClientProvider backend.RemoteDynamicClientProvider
	AuthTokenExpirationSeconds  int64

	// DefaultRuntime is the value passed to backend.CreateRequest.RuntimeFallback
	// when a Worker CR omits spec.runtime. Sourced from
	// AGENTTEAMS_DEFAULT_WORKER_RUNTIME (Config.DefaultWorkerRuntime). Empty means
	// "no operator preference" — backend.ResolveRuntime will fall back to
	// "qwenpaw".
	DefaultRuntime string

	// DefaultBackendRuntime is the cluster-level default backendRuntime ("pod" or "sandbox").
	// Used when Worker CR's spec.backendRuntime is not set.
	// Sourced from AGENTTEAMS_WORKER_BACKEND_RUNTIME env var.
	DefaultBackendRuntime string

	// ControllerName identifies this controller instance. Stamped on every
	// Pod/SA/Secret created under this reconciler via the
	// agentteams.io/controller label so multiple controller instances sharing a
	// namespace do not cross-watch each other's resources.
	ControllerName string

	// KubeMode is "embedded" or "incluster" (Config.KubeMode). Hot-apply
	// dials the worker container's console directly, which is only
	// addressable in embedded (docker) mode.
	KubeMode string

	// ContainerPrefix is the effective worker container name prefix
	// (Config.ContainerPrefix) used to build the worker console URL for
	// hot-apply — the same derivation the server-side proxies use.
	ContainerPrefix string

	// subagentModelURLFor overrides the worker console base URL for
	// subagent model hot-apply (tests). nil → derived from
	// ContainerPrefix + EffectiveWorkerConsolePort.
	subagentModelURLFor func(w *v1beta1.Worker, spec v1beta1.WorkerSpec) string

	// envsURLFor overrides the worker console base URL for LLM stream
	// timeout hot-apply (tests). nil → the same derivation the subagent
	// model dial uses.
	envsURLFor func(w *v1beta1.Worker, spec v1beta1.WorkerSpec) string

	// AuthCache is cleared after deleting a rotated Edge Worker's
	// ServiceAccount so old SA tokens cannot pass via cached TokenReview.
	AuthCache interface{ InvalidateCache() }

	// WorkerDepsStorageBucket/Endpoint identify the main workspace OSS bucket
	// used for the built-in sandbox token/env/data mounts.
	WorkerDepsStorageBucket   string
	WorkerDepsStorageEndpoint string
	MountAuthType             string
	MountRoleName             string
}

func (r *WorkerReconciler) Reconcile(ctx context.Context, req reconcile.Request) (retres reconcile.Result, reterr error) {
	start := time.Now()
	defer func() { metrics.Observe("worker", start, reterr) }()

	logger := log.FromContext(ctx)

	var worker v1beta1.Worker
	if err := r.Get(ctx, req.NamespacedName, &worker); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	// A legacy or directly created CR can share the Manager's credentials.
	// Even normal cleanup would destroy shared resources.
	validateIdentity := v1beta1.ValidateWorkerIdentity
	if r.ManagerLocalpart == "teami" || worker.Status.MatrixUserID == "" {
		validateIdentity = v1beta1.ValidateNewWorkerIdentity
	}
	if err := validateIdentity(worker.Name, worker.Spec.WorkerName); err != nil {
		base := client.MergeFrom(worker.DeepCopy())
		if !worker.DeletionTimestamp.IsZero() {
			if controllerutil.RemoveFinalizer(&worker, finalizerName) {
				return reconcile.Result{}, r.Patch(ctx, &worker, base)
			}
			return reconcile.Result{}, nil
		}
		if worker.Status.Phase == "Failed" && worker.Status.Message == err.Error() {
			return reconcile.Result{}, nil
		}
		worker.Status.Phase, worker.Status.Message = "Failed", err.Error()
		return reconcile.Result{}, r.Status().Patch(ctx, &worker, base)
	}

	if worker.DeletionTimestamp.IsZero() {
		_, err := v1beta1.ResolveProfile(worker.Spec.Runtime, worker.Spec.Subscription)
		if err != nil {
			return reconcile.Result{}, err
		}

	}
	patchBase := client.MergeFrom(worker.DeepCopy())

	// Shared MemberState captured by the defer so phase computation can
	// observe the actual container state recorded during reconcile.
	state := &MemberState{}

	// Unified status patch at the end of every reconcile. ObservedGeneration
	// is only written when reconcile succeeds, preventing the infinite-loop
	// bug where a failed status write triggered re-reconcile with
	// Generation != ObservedGeneration.
	defer func() {
		if !worker.DeletionTimestamp.IsZero() {
			return
		}
		if isEdgeWorker(&worker) && reterr == nil {
			if edgeHeartbeatStale(worker.Status.LastHeartbeat, edgeHeartbeatTimeout) {
				worker.Status.Phase = "Pending"
			} else if worker.Status.Phase == "" {
				worker.Status.Phase = "Pending"
			}
		} else {
			worker.Status.Phase = computeWorkerPhase(&worker, state.ContainerState, reterr)
		}
		if worker.Status.Phase != "Running" {
			worker.Status.AutonomousChecksReportedAt = ""
			worker.Status.SkillHotReloadSpecHash = ""
		}
		if reterr == nil {
			worker.Status.RetryingGeneration = 0
			// Deleting the previous container is only the first half of a
			// replacement. A failed create on the next pass is still an update.
			if state.ContainerState != "stopping" || worker.Spec.DesiredState() != "Running" {
				worker.Status.ObservedGeneration = worker.Generation
			}
			worker.Status.Message = state.statusMessage()
		} else {
			worker.Status.RetryingGeneration = worker.Generation
			worker.Status.Message = reterr.Error()
		}
		if err := r.Status().Patch(ctx, &worker, patchBase); err != nil {
			logger.Error(err, "failed to patch worker status")
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
	}()

	if !worker.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&worker, finalizerName) {
			return r.reconcileDelete(ctx, &worker)
		}
		return reconcile.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(&worker, finalizerName) {
		base := worker.DeepCopy()
		controllerutil.AddFinalizer(&worker, finalizerName)
		if err := r.Patch(ctx, &worker, client.MergeFrom(base)); err != nil {
			return reconcile.Result{}, err
		}
	}

	return r.reconcileNormal(ctx, &worker, state)
}

func isEdgeWorker(w *v1beta1.Worker) bool {
	return w != nil && w.Spec.DeployMode != nil && *w.Spec.DeployMode == v1beta1.DeployModeEdge
}

func edgeHeartbeatStale(lastHeartbeat string, timeout time.Duration) bool {
	if lastHeartbeat == "" {
		return true
	}
	ts, err := time.Parse(time.RFC3339, lastHeartbeat)
	if err != nil {
		return true
	}
	return time.Since(ts) > timeout
}

// reconcileNormal builds a MemberContext from the Worker CR, runs the shared
// member reconcile phases, and writes runtime state back to Worker.Status.
func (r *WorkerReconciler) reconcileNormal(ctx context.Context, w *v1beta1.Worker, state *MemberState) (reconcile.Result, error) {
	logger := log.FromContext(ctx)
	var targetHandoff *service.WorkerHandoff
	var handoffETag string
	if w.Annotations[service.WorkerRuntimeHandoffAnnotation] != "" && r.RuntimeStore != nil {
		record, etag, err := r.RuntimeStore.ResumeStop(ctx, w.Spec.EffectiveWorkerName(w.Name))
		if err != nil {
			return reconcile.Result{}, err
		}
		op := record.Handoff
		if op != nil && op.Phase != "completed" {
			switch op.Phase {
			case "stopping", "stopped":
				return r.reconcileHandoffSource(ctx, w, op, etag, state)
			case "creating", "recovering":
				if w.Spec.DesiredState() == "Running" && w.Spec.DesiredContainerMan() {
					if w.Spec.DeploymentRuntime() != op.TargetRuntime {
						return reconcile.Result{RequeueAfter: handoffPoll}, r.applyHandoffTargetSpec(ctx, w, op)
					}
					if w.Spec.Image != "" && w.Spec.Image != op.TargetImage {
						return reconcile.Result{}, fmt.Errorf("Worker image changed during handoff")
					}
					targetHandoff, handoffETag = op, etag
				}
			}
		}
	}

	deps := MemberDeps{
		RuntimeStore:                r.RuntimeStore,
		ObservabilityReader:         r.ObservabilityReader,
		Provisioner:                 r.Provisioner,
		Deployer:                    r.Deployer,
		Backend:                     r.Backend,
		EnvBuilder:                  r.EnvBuilder,
		ResourcePrefix:              r.ResourcePrefix,
		DefaultRuntime:              r.DefaultRuntime,
		GatewayClient:               r.GatewayClient,
		DynamicClient:               r.DynamicClient,
		RemoteDynamicClientProvider: r.RemoteDynamicClientProvider,
		AuthTokenExpirationSeconds:  r.AuthTokenExpirationSeconds,
		ControllerName:              r.ControllerName,
		WorkerDepsStorageBucket:     r.WorkerDepsStorageBucket,
		WorkerDepsStorageEndpoint:   r.WorkerDepsStorageEndpoint,
		MountAuthType:               r.MountAuthType,
		MountRoleName:               r.MountRoleName,
	}
	effectiveSpec, resourceSpec, updateStrategy, err := r.effectiveWorkerSpec(ctx, w, false)
	if err != nil {
		return reconcile.Result{}, err
	}
	if err := validateWorkerDeploymentTargetImmutable(w, effectiveSpec); err != nil {
		return reconcile.Result{}, err
	}
	// Team-wide startup-only LLM tuning defaults (read-time merge), same
	// gating pattern: only when at least one worker value is unset (the
	// check keeps the List call rare). Resolved before the container
	// context is built so both consumers see the same effective values:
	// the pod spec hash (recreate trigger, merged into the spec before
	// hashing) and the container env projection (mctx.TeamLlmTuning via
	// resolveLlmTuningEnv).
	var teamLlmTuning map[string]string
	if w.Annotations[v1beta1.AnnotationWorkerTeamName] != "" &&
		!allLlmTuningSet(w.Spec) {
		teamLlmTuning = r.owningTeamLlmTuning(ctx, w)
	}
	mctx := r.workerMemberContextWithSpec(w, effectiveSpec, resourceSpec, updateStrategy, teamLlmTuning)
	mctx.TeamName, err = r.workerTeamName(ctx, w)
	if err != nil {
		return reconcile.Result{}, err
	}
	teamRole, inTeam, err := r.teamRoleForWorker(ctx, w.Namespace, w.Name)
	if err != nil {
		return reconcile.Result{}, err
	}
	// Runtime identity comes from registered Team membership, independently of
	// the standalone infrastructure owner. Include startup-only identity in the
	// applied hash so joining, changing role, and leaving converge once. The
	// owning team admin's operator permission level (AgentTeams ISSUE-6) is
	// folded in as well so a permissionLevel change converges through
	// container recreation.
	skillBaseHash := ""
	workerRuntime := backend.ResolveRuntime(effectiveSpec.DeploymentRuntime(), r.DefaultRuntime)
	if workerRuntime == backend.RuntimeHermes || workerRuntime == backend.RuntimeOpenHuman {
		withoutSkills := effectiveSpec
		withoutSkills.Skills = nil
		skillBaseHash = workerPodHash(withoutSkills, workerRuntime, mctx.BackendRuntime, resourceSpec, teamLlmTuning)
	}
	if inTeam {
		mctx.AgentRole = teamRole
		mctx.OperatorPermissionLevel = r.owningTeamAdminPermissionLevel(ctx, w)
		mctx.AppliedSpecHash = workerTeamPodHash(mctx.AppliedSpecHash, mctx.TeamName, teamRole)
		mctx.AppliedSpecHash = workerOperatorPermissionHash(mctx.AppliedSpecHash, mctx.OperatorPermissionLevel)
		if skillBaseHash != "" {
			skillBaseHash = workerTeamPodHash(skillBaseHash, mctx.TeamName, teamRole)
		}
	} else {
		mctx.TeamName = ""
	}
	skillsCanReload := workerCanApplySkillUpdate(w.Status, skillBaseHash)
	mctx.SpecChanged = w.Status.SpecHash != "" && w.Status.SpecHash != mctx.AppliedSpecHash && !skillsCanReload
	if targetHandoff == nil {
		handled, err := r.reconcileWorkerPromptMigration(ctx, w, mctx, false)
		if handled || err != nil {
			return reconcile.Result{RequeueAfter: handoffPoll}, err
		}
	}
	if targetHandoff == nil && r.RuntimeStore != nil && mctx.SpecChanged && effectiveSpec.DesiredContainerMan() && effectiveSpec.DesiredState() == "Running" && !isEdgeWorker(w) {
		handled, err := r.beginDesiredRuntimeHandoff(ctx, w, mctx)
		if err != nil || handled {
			return reconcile.Result{RequeueAfter: handoffPoll}, err
		}
	}
	effectiveRuntime := backend.ResolveRuntime(effectiveSpec.DeploymentRuntime(), r.DefaultRuntime)
	configOwnedByTeam := inTeam && backend.UsesMemberRuntimeConfig(effectiveRuntime)
	skillsBeforeConfig := backend.UsesMemberRuntimeConfig(effectiveRuntime)

	if effectiveSpec.ModelProvider != "" && r.GatewayClient != nil {
		info, err := r.GatewayClient.ResolveModelProvider(ctx, effectiveSpec.ModelProvider)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("resolve model provider %q: %w", effectiveSpec.ModelProvider, err)
		}
		mctx.ModelProviderInfo = info
	}
	configContext := mctx
	if !inTeam {
		grants, err := humanWorkerGrants(ctx, r.Client, w.Namespace)
		if err != nil {
			return reconcile.Result{}, err
		}
		configContext.HumanMatrixIDs = grants[w.Name]
		configContext.Spec = withHumanWorkerGrants(configContext.Spec, grants[w.Name])
	}
	if inTeam && teamRole == RoleTeamLeader {
		configContext.Role = RoleTeamLeader
		if effectiveRuntime == backend.RuntimeOpenClaw {
			configContext.TeamHeartbeat, err = r.owningTeamHeartbeat(ctx, w)
			if err != nil {
				return reconcile.Result{}, err
			}
		}
	}
	// Team-wide subagent model default (read-time merge). Only workers
	// without an explicit value consult the team, and only when they are
	// actually team members (annotation check keeps the List call rare).
	if w.Spec.SubagentModel == "" && w.Annotations[v1beta1.AnnotationWorkerTeamName] != "" {
		configContext.TeamSubagentModel = r.owningTeamSubagentModel(ctx, w)
	}
	// Team-wide LLM stream timeout defaults (read-time merge), same gating:
	// only when the worker is actually a team member and at least one value
	// is not set explicitly (the annotation check keeps the List call rare).
	if w.Annotations[v1beta1.AnnotationWorkerTeamName] != "" &&
		(w.Spec.LlmStreamFirstContentTimeout == "" || w.Spec.LlmStreamIdleTimeout == "") {
		configContext.TeamLlmStreamFirstContentTimeout, configContext.TeamLlmStreamIdleTimeout = r.owningTeamLlmStreamTimeouts(ctx, w)
	}

	if mctx.DeployMode == v1beta1.DeployModeEdge {
		// Edge UUID rotation: when the UUID label changes, delete the SA so any
		// previously issued long-lived tokens are invalidated. The next call to
		// EdgeHandler.ExchangeToken will recreate the SA and mint a fresh token
		// bound to the new UUID. Skipped on first issuance (appliedUUID empty).
		currentUUID := w.Labels[v1beta1.LabelWorkerEdgeUUID]
		appliedUUID := w.Annotations[v1beta1.AnnotationEdgeAppliedUUID]
		if currentUUID != "" && appliedUUID != "" && currentUUID != appliedUUID {
			if err := r.Provisioner.DeleteServiceAccount(ctx, w.Name); err != nil {
				logger.Error(err, "failed to delete SA during edge UUID rotation")
				return reconcile.Result{}, err
			}
			if r.AuthCache != nil {
				r.AuthCache.InvalidateCache()
			}
			if w.Annotations == nil {
				w.Annotations = make(map[string]string)
			}
			w.Annotations[v1beta1.AnnotationEdgeAppliedUUID] = currentUUID
			if err := r.Update(ctx, w); err != nil {
				return reconcile.Result{}, err
			}
			logger.Info("edge UUID rotated, SA deleted", "oldUUID", appliedUUID, "newUUID", currentUUID)
		}
		// Edge workers run off-cluster: the controller does not manage Pods,
		// Services, or Expose for them. SA lifecycle is driven on demand by
		// EdgeHandler.ExchangeToken. The lightweight controller path still
		// provisions Matrix/gateway credentials and writes runtime.yaml for the
		// remote-managed local worker.
		if res, err := ReconcileMemberInfra(ctx, deps, mctx, state); err != nil || res.RequeueAfter > 0 {
			applyMemberStateToWorker(w, state)
			return res, err
		}
		if err := EnsureModelProviderAuth(ctx, deps, mctx, state); err != nil {
			applyMemberStateToWorker(w, state)
			return reconcile.Result{}, err
		}
		// Skill assignment remains owned by WorkerReconciler even when the
		// TeamReconciler owns this Worker's Team-scoped runtime config.
		reconcileMemberSkills(ctx, deps, configContext, state)
		if !configOwnedByTeam {
			if err := ReconcileMemberConfig(ctx, deps, configContext, state); err != nil {
				applyMemberStateToWorker(w, state)
				return reconcile.Result{}, err
			}
		} else {
			logger.Info("worker runtime config owned by TeamReconciler, skipping standalone config reconcile", "worker", w.Name, "team", mctx.TeamName)
		}
		applyMemberStateToWorker(w, state)
		w.Status.SpecHash = mctx.AppliedSpecHash
		return reconcile.Result{RequeueAfter: edgeReconcileInterval}, nil
	}

	// Validate cross-cluster deployment fields before entering phases.
	if err := ValidateMemberDeployment(mctx); err != nil {
		return reconcile.Result{}, err
	}

	if res, err := ReconcileMemberInfra(ctx, deps, mctx, state); err != nil || res.RequeueAfter > 0 {
		applyMemberStateToWorker(w, state)
		return res, err
	}
	if targetHandoff == nil && w.Status.SpecHash == "" && state.ProvResult != nil {
		if handled, err := r.reconcileWorkerPromptMigration(ctx, w, mctx, true); handled || err != nil {
			applyMemberStateToWorker(w, state)
			return reconcile.Result{RequeueAfter: handoffPoll}, err
		}
	}
	if err := EnsureModelProviderAuth(ctx, deps, mctx, state); err != nil {
		applyMemberStateToWorker(w, state)
		return reconcile.Result{}, err
	}
	if err := EnsureMemberServiceAccount(ctx, deps, mctx); err != nil {
		applyMemberStateToWorker(w, state)
		return reconcile.Result{}, err
	}
	// QwenPaw consumes the desired runtime snapshot immediately, so make its
	// canonical Skill files available first. File-configured runtimes keep the
	// historical package/config-before-Skill order so package-provided Skills
	// can satisfy the same canonical assignment.
	if skillsBeforeConfig {
		reconcileMemberSkills(ctx, deps, configContext, state)
	}
	if !configOwnedByTeam {
		if err := ReconcileMemberConfig(ctx, deps, configContext, state); err != nil {
			applyMemberStateToWorker(w, state)
			return reconcile.Result{}, err
		}
	} else {
		logger.Info("worker runtime config owned by TeamReconciler, skipping standalone config reconcile", "worker", w.Name, "team", mctx.TeamName)
		if r.RuntimeStore != nil && w.Annotations[v1beta1.AnnotationPromptSource] == v1beta1.PromptSourceWorkspace {
			if err := service.RequireWorkspacePromptRuntimeConfig(ctx, r.RuntimeStore.Storage, mctx.RuntimeName, effectiveRuntime); err != nil {
				state.Message = "Waiting for the team workspace prompt configuration"
				return reconcile.Result{RequeueAfter: handoffPoll}, nil
			}
		}
	}
	if !skillsBeforeConfig {
		reconcileMemberSkills(ctx, deps, configContext, state)
	}
	var containerResult reconcile.Result
	if targetHandoff != nil {
		containerResult, err = r.reconcileHandoffTarget(ctx, w, deps, mctx, state, targetHandoff, handoffETag)
	} else {
		containerResult, err = ReconcileMemberContainer(ctx, deps, mctx, state)
	}
	if err != nil || containerResult.RequeueAfter > 0 {
		applyMemberStateToWorker(w, state)
		return containerResult, err
	}
	applyDeploymentTargetStatus(w, mctx)
	svcName, err := ReconcileMemberService(ctx, &mctx, &deps)
	if err != nil {
		applyMemberStateToWorker(w, state)
		return reconcile.Result{}, err
	}
	// Stamp or remove the service-name label on the Worker CR.
	// IMPORTANT: snapshot base BEFORE mutating w so MergeFrom produces
	// a non-empty patch — capturing base after the mutation makes the
	// diff identical and the label change never lands.
	base := w.DeepCopy()
	if labelChanged := reconcileWorkerSvcLabel(w, svcName); labelChanged {
		if err := r.Patch(ctx, w, client.MergeFrom(base)); err != nil {
			return reconcile.Result{}, fmt.Errorf("patch worker svc label: %w", err)
		}
	}
	_ = ReconcileMemberExpose(ctx, deps, mctx, state)
	if w.Annotations[v1beta1.WorkerAPIDomain] != "" && w.Spec.DesiredState() == "Running" {
		if hg, ok := r.GatewayClient.(*gateway.HigressClient); ok {
			if err := hg.RefreshWorkerAPI(ctx, r.ContainerPrefix+w.Name, w.Name); err != nil {
				log.FromContext(ctx).V(1).Info("Worker API source not ready", "worker", w.Name)
			}
		}
	}
	applyMemberStateToWorker(w, state)
	// Sleeping retains the old container. Its applied hash must survive a
	// Harness/image update so waking deletes it instead of starting it again.
	if mctx.Spec.DesiredState() == "Running" {
		w.Status.SpecHash = mctx.AppliedSpecHash
		w.Status.SkillHotReloadBaseHash = skillBaseHash
		if skillsCanReload {
			w.Status.SkillHotReloadSpecHash = mctx.AppliedSpecHash
		}
	}
	applyDeploymentTargetStatus(w, mctx)

	// Hot-apply a changed subagent model to the running worker process
	// (#1292 Part 3): the declarative chain (openclaw.json → bridge →
	// agent.json) updates the file, but a running process keeps its
	// in-memory config until it is dialed. Best-effort — a failed dial
	// leaves the annotation unset and the periodic reconcile retries.
	r.applySubagentModelHot(ctx, w, effectiveSpec, configContext, state)

	// Hot-apply the primary model as well: `model` is excluded from the
	// container-recreation hash (config-only), so without this dial a running
	// qwenpaw process kept the old in-memory model until a restart. Uses the
	// same model-settings endpoint (mutates agent.json + schedules an
	// in-process agent reload).
	r.applyActiveModelHot(ctx, w, effectiveSpec, state)

	// Hot-apply changed LLM stream timeouts to the running worker process
	// via the QwenPaw envs API (the runtime re-reads the envs on every
	// stream, so no restart is needed). Same best-effort contract as the
	// subagent model dial.
	r.applyLlmStreamTimeoutsHot(ctx, w, effectiveSpec, configContext, state)

	r.reconcileManagerAccess(ctx, w, mctx, state)

	if w.Status.ObservedGeneration == 0 {
		logger.Info("worker created", "name", w.Name, "roomID", w.Status.RoomID)
	} else if w.Generation != w.Status.ObservedGeneration {
		logger.Info("worker updated", "name", w.Name)
	}

	requeueAfter := minPositiveDuration(reconcileInterval, state.RequeueAfter)
	return reconcile.Result{RequeueAfter: requeueAfter}, nil
}

// owningTeamSubagentModel returns the subagent model declared on the team
// that owns this worker (the fallback for workers without an explicit
// subagentModel). It mirrors the ownership lookup in workerTeamName — by
// scanning Team.spec.workerMembers rather than trusting the annotation, it
// is correct whether or not the team has a display alias. A lookup failure
// degrades to "" (no default), never to a reconcile error.
func (r *WorkerReconciler) owningTeamSubagentModel(ctx context.Context, w *v1beta1.Worker) string {
	var teams v1beta1.TeamList
	if err := r.List(ctx, &teams, client.InNamespace(w.Namespace)); err != nil {
		logger := log.FromContext(ctx)
		logger.Error(err, "list teams for subagent model default (non-fatal)", "worker", w.Name)
		return ""
	}
	for i := range teams.Items {
		team := &teams.Items[i]
		for _, member := range team.Spec.WorkerMembers {
			if member.Name == w.Name {
				return team.Spec.SubagentModel
			}
		}
	}
	return ""
}

// owningTeamLlmStreamTimeouts returns the LLM stream timeout defaults
// declared on the team that owns this worker (the fallback for workers
// without an explicit value). It mirrors owningTeamSubagentModel: it scans
// Team.spec.workerMembers rather than trusting the annotation, and a lookup
// failure degrades to empty strings (no default), never to a reconcile
// error.
func (r *WorkerReconciler) owningTeamLlmStreamTimeouts(ctx context.Context, w *v1beta1.Worker) (string, string) {
	var teams v1beta1.TeamList
	if err := r.List(ctx, &teams, client.InNamespace(w.Namespace)); err != nil {
		logger := log.FromContext(ctx)
		logger.Error(err, "list teams for LLM stream timeout defaults (non-fatal)", "worker", w.Name)
		return "", ""
	}
	for i := range teams.Items {
		team := &teams.Items[i]
		for _, member := range team.Spec.WorkerMembers {
			if member.Name == w.Name {
				return team.Spec.LlmStreamFirstContentTimeout, team.Spec.LlmStreamIdleTimeout
			}
		}
	}
	return "", ""
}

// allLlmTuningSet reports whether every startup-only LLM tuning field is set
// explicitly on the worker spec (gate for the team-defaults List call).
func allLlmTuningSet(spec v1beta1.WorkerSpec) bool {
	vals := []string{
		spec.LlmMaxRetries, spec.LlmBackoffBase, spec.LlmBackoffCap,
		spec.LlmMaxConcurrent, spec.LlmMaxQpm, spec.LlmRateLimitPause,
		spec.LlmRateLimitJitter, spec.LlmAcquireTimeout,
	}
	for _, v := range vals {
		if v == "" {
			return false
		}
	}
	return true
}

// owningTeamLlmTuning returns the team-wide startup-only LLM tuning defaults
// for the worker's owning team (keyed by the QWENPAW_LLM_* env name), or an
// empty map. Non-fatal: a List error degrades to "no team defaults".
func (r *WorkerReconciler) owningTeamLlmTuning(ctx context.Context, w *v1beta1.Worker) map[string]string {
	var teams v1beta1.TeamList
	if err := r.List(ctx, &teams, client.InNamespace(w.Namespace)); err != nil {
		logger := log.FromContext(ctx)
		logger.Error(err, "list teams for LLM tuning defaults (non-fatal)", "worker", w.Name)
		return nil
	}
	for i := range teams.Items {
		team := &teams.Items[i]
		for _, member := range team.Spec.WorkerMembers {
			if member.Name == w.Name {
				t := &team.Spec
				m := map[string]string{}
				if t.LlmMaxRetries != "" {
					m["QWENPAW_LLM_MAX_RETRIES"] = t.LlmMaxRetries
				}
				if t.LlmBackoffBase != "" {
					m["QWENPAW_LLM_BACKOFF_BASE"] = t.LlmBackoffBase
				}
				if t.LlmBackoffCap != "" {
					m["QWENPAW_LLM_BACKOFF_CAP"] = t.LlmBackoffCap
				}
				if t.LlmMaxConcurrent != "" {
					m["QWENPAW_LLM_MAX_CONCURRENT"] = t.LlmMaxConcurrent
				}
				if t.LlmMaxQpm != "" {
					m["QWENPAW_LLM_MAX_QPM"] = t.LlmMaxQpm
				}
				if t.LlmRateLimitPause != "" {
					m["QWENPAW_LLM_RATE_LIMIT_PAUSE"] = t.LlmRateLimitPause
				}
				if t.LlmRateLimitJitter != "" {
					m["QWENPAW_LLM_RATE_LIMIT_JITTER"] = t.LlmRateLimitJitter
				}
				if t.LlmAcquireTimeout != "" {
					m["QWENPAW_LLM_ACQUIRE_TIMEOUT"] = t.LlmAcquireTimeout
				}
				return m
			}
		}
	}
	return nil
}

// owningTeamAdminPermissionLevel resolves the permission level of the admin
// Human of the Team that owns this worker (Team.spec.admin.name -> Human
// CR spec.permissionLevel in the worker's namespace: 1 = systemAdmin/L1,
// 2 = team member, 3 = worker). It returns 0 when the worker is not a
// member of any team, the owning team declares no admin, the admin Human
// does not exist, or the lookup fails; in every case buildMemberWorkerEnv
// then leaves QWENPAW_OPERATOR_PERMISSION_LEVEL unset and the QwenPaw
// runtime approval gate keeps its product default (AgentTeams ISSUE-6).
func (r *WorkerReconciler) owningTeamAdminPermissionLevel(ctx context.Context, w *v1beta1.Worker) int {
	logger := log.FromContext(ctx)
	var teams v1beta1.TeamList
	if err := r.List(ctx, &teams, client.InNamespace(w.Namespace)); err != nil {
		logger.Error(err, "list teams for operator permission level (non-fatal)", "worker", w.Name)
		return 0
	}
	for i := range teams.Items {
		team := &teams.Items[i]
		memberOf := false
		for _, member := range team.Spec.WorkerMembers {
			if member.Name == w.Name {
				memberOf = true
				break
			}
		}
		if !memberOf || team.Spec.Admin == nil || team.Spec.Admin.Name == "" {
			continue
		}
		var human v1beta1.Human
		if err := r.Get(ctx, types.NamespacedName{Namespace: w.Namespace, Name: team.Spec.Admin.Name}, &human); err != nil {
			logger.Error(err, "get team admin human for operator permission level (non-fatal)",
				"team", team.Name, "admin", team.Spec.Admin.Name, "worker", w.Name)
			return 0
		}
		return human.Spec.PermissionLevel
	}
	return 0
}

func (r *WorkerReconciler) workerTeamName(ctx context.Context, w *v1beta1.Worker) (string, error) {
	if teamName := w.Annotations[v1beta1.AnnotationWorkerTeamName]; teamName != "" {
		return teamName, nil
	}
	var teams v1beta1.TeamList
	if err := r.List(ctx, &teams, client.InNamespace(w.Namespace)); err != nil {
		return "", fmt.Errorf("list teams for worker %q: %w", w.Name, err)
	}
	sort.Slice(teams.Items, func(i, j int) bool {
		return teams.Items[i].Name < teams.Items[j].Name
	})
	for _, team := range teams.Items {
		for _, member := range team.Spec.WorkerMembers {
			if member.Name == w.Name {
				return team.Spec.EffectiveTeamName(team.Name), nil
			}
		}
	}
	return "", nil
}

// reconcileDelete cleans up all infrastructure for the Worker and then removes
// the finalizer.
func (r *WorkerReconciler) reconcileDelete(ctx context.Context, w *v1beta1.Worker) (reconcile.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("deleting worker", "name", w.Name)

	if _, inTeam, err := r.teamRoleForWorker(ctx, w.Namespace, w.Name); err != nil {
		return reconcile.Result{}, err
	} else if inTeam {
		logger.Info("worker deletion blocked while referenced by Team", "name", w.Name)
		return reconcile.Result{RequeueAfter: reconcileInterval}, nil
	}

	if result, err := r.finishDeletingHandoffSource(ctx, w); err != nil || result.RequeueAfter > 0 {
		return result, err
	}
	if domain := w.Annotations[v1beta1.WorkerAPIDomain]; domain != "" {
		if hg, ok := r.GatewayClient.(*gateway.HigressClient); ok {
			state, err := hg.WorkerAPIStatus(ctx, w.Name, domain)
			if err != nil {
				return reconcile.Result{}, err
			}
			if state.Enabled {
				if _, err = hg.PublishWorkerAPI(ctx, w.Name, domain, "", "disable", state.Revision); err != nil {
					return reconcile.Result{}, err
				}
			}
		}
	}
	deps := MemberDeps{
		ObservabilityReader:         r.ObservabilityReader,
		Provisioner:                 r.Provisioner,
		Deployer:                    r.Deployer,
		Backend:                     r.Backend,
		EnvBuilder:                  r.EnvBuilder,
		ResourcePrefix:              r.ResourcePrefix,
		DefaultRuntime:              r.DefaultRuntime,
		GatewayClient:               r.GatewayClient,
		DynamicClient:               r.DynamicClient,
		RemoteDynamicClientProvider: r.RemoteDynamicClientProvider,
		AuthTokenExpirationSeconds:  r.AuthTokenExpirationSeconds,
		ControllerName:              r.ControllerName,
		WorkerDepsStorageBucket:     r.WorkerDepsStorageBucket,
		WorkerDepsStorageEndpoint:   r.WorkerDepsStorageEndpoint,
		MountAuthType:               r.MountAuthType,
		MountRoleName:               r.MountRoleName,
	}
	effectiveSpec, resourceSpec, updateStrategy, err := r.effectiveWorkerSpec(ctx, w, true)
	if err != nil {
		return reconcile.Result{}, err
	}
	effectiveSpec = workerSpecWithAppliedDeploymentTarget(effectiveSpec, w.Status)
	mctx := r.workerMemberContextWithSpec(w, effectiveSpec, resourceSpec, updateStrategy, nil)

	_ = ReconcileMemberDelete(ctx, deps, mctx)
	if rev := w.Spec.SecureEnvRevision; rev != "" {
		secret, err := secureenv.Read(ctx, r.Client, w.Namespace, w.Name, w.UID, rev)
		if client.IgnoreNotFound(err) != nil {
			return reconcile.Result{}, err
		}
		if secret != nil {
			if err := client.IgnoreNotFound(r.Delete(ctx, secret)); err != nil {
				return reconcile.Result{}, err
			}
		}
	}

	if r.ManagerConfig != nil && r.ManagerConfig.Enabled() {
		workerMatrixID := r.Provisioner.MatrixUserID(w.Name)
		if err := r.ManagerConfig.UpdateManagerGroupAllowFrom(workerMatrixID, false); err != nil {
			logger.Error(err, "failed to update Manager groupAllowFrom (non-fatal)")
		}
	}

	base := w.DeepCopy()
	controllerutil.RemoveFinalizer(w, finalizerName)
	if err := r.Patch(ctx, w, client.MergeFrom(base)); err != nil {
		return reconcile.Result{}, err
	}

	logger.Info("worker deleted", "name", w.Name)
	return reconcile.Result{}, nil
}

// reconcileManagerAccess grants standalone Workers publish rights into the
// Manager's group DM room and removes that right for non-leader Team members.
func (r *WorkerReconciler) reconcileManagerAccess(ctx context.Context, w *v1beta1.Worker, mctx MemberContext, state *MemberState) {
	if r.ManagerConfig == nil || !r.ManagerConfig.Enabled() {
		return
	}
	logger := log.FromContext(ctx)
	runtimeName := mctx.RuntimeName

	role, inTeam, err := r.teamRoleForWorker(ctx, w.Namespace, w.Name)
	if err != nil {
		logger.Error(err, "failed to check Team membership before Manager access update (non-fatal)", "worker", w.Name)
	}
	if inTeam {
		// TeamReconciler owns Team-scoped Manager access and channel policies.
		if role != RoleTeamLeader {
			if w.Status.RoomID != "" {
				// #1079: skip the force-leave when the Manager is already out of
				// the worker's personal room (the steady state). ForceLeaveRoom is
				// fire-and-forget, so re-firing it on every worker reconcile floods
				// the admin room; IsUserInRoom is queried with the homeserver-admin
				// token so it is authoritative, and reports true on a lookup error
				// to keep the removal reachable.
				managerMatrixID := r.ManagerConfig.MatrixUserID(service.ManagerAccount(r.ManagerLocalpart))
				if inRoom, _ := r.Provisioner.IsUserInRoom(ctx, w.Status.RoomID, managerMatrixID); inRoom {
					if err := r.Provisioner.ForceLeaveRoom(
						ctx,
						managerMatrixID,
						w.Status.RoomID,
					); err != nil {
						logger.Error(err, "failed to remove Manager from Team worker personal room (non-fatal)", "worker", w.Name, "roomID", w.Status.RoomID)
					}
				}
			}
			if err := r.ManagerConfig.UpdateManagerGroupAllowFrom(r.ManagerConfig.MatrixUserID(runtimeName), false); err != nil {
				logger.Error(err, "failed to revoke standalone Manager groupAllowFrom for Team worker (non-fatal)", "worker", w.Name, "runtimeName", runtimeName)
			}
		}
		return
	}

	// WorkerReconciler only handles standalone workers. Grant group-DM
	// publish rights for the standalone worker.
	if state.ProvResult != nil {
		if err := r.ManagerConfig.UpdateManagerGroupAllowFrom(state.ProvResult.MatrixUserID, true); err != nil {
			logger.Error(err, "failed to update Manager groupAllowFrom (non-fatal)")
		}
	}

}

func (r *WorkerReconciler) owningTeamHeartbeat(ctx context.Context, w *v1beta1.Worker) (*agentconfig.HeartbeatConfig, error) {
	var teams v1beta1.TeamList
	if err := r.List(ctx, &teams, client.InNamespace(w.Namespace)); err != nil {
		return nil, fmt.Errorf("list teams for heartbeat: %w", err)
	}
	for _, team := range teams.Items {
		for _, member := range team.Spec.WorkerMembers {
			if member.Name == w.Name && member.Role == RoleTeamLeader.String() {
				return &agentconfig.HeartbeatConfig{Enabled: team.Spec.HeartbeatEvery != "" && team.Spec.HeartbeatEvery != "0m", Every: team.Spec.HeartbeatEvery}, nil
			}
		}
	}
	return nil, nil
}

func (r *WorkerReconciler) teamRoleForWorker(ctx context.Context, namespace, workerName string) (MemberRole, bool, error) {
	if r.Client == nil || workerName == "" {
		return "", false, nil
	}

	var teams v1beta1.TeamList
	if err := r.List(ctx, &teams, client.InNamespace(namespace)); err != nil {
		return "", false, fmt.Errorf("list teams: %w", err)
	}

	for _, team := range teams.Items {
		for _, ref := range team.Spec.WorkerMembers {
			if ref.Name != workerName {
				continue
			}
			if ref.Role == RoleTeamLeader.String() {
				return RoleTeamLeader, true, nil
			}
			return RoleTeamWorker, true, nil
		}
	}
	return "", false, nil
}

func (r *WorkerReconciler) effectiveWorkerSpec(_ context.Context, w *v1beta1.Worker, _ bool) (v1beta1.WorkerSpec, *v1beta1.AgentResourceRequirements, string, error) {
	spec := *w.Spec.DeepCopy()
	return spec, spec.Resources, "", nil
}

func validateWorkerDeploymentTargetImmutable(w *v1beta1.Worker, desired v1beta1.WorkerSpec) error {
	if w.Status.DeployMode == "" {
		return nil
	}
	currentMode := w.Status.DeployMode
	if currentMode == "" {
		currentMode = v1beta1.DeployModeLocal
	}
	desiredMode := workerSpecDeploymentMode(desired)
	if currentMode != desiredMode {
		return fmt.Errorf("spec.deployMode cannot be changed after the Worker runtime has been provisioned; delete and recreate the Worker to move it (current=%s, desired=%s)",
			currentMode,
			desiredMode)
	}
	return nil
}

func workerSpecWithAppliedDeploymentTarget(spec v1beta1.WorkerSpec, status v1beta1.WorkerStatus) v1beta1.WorkerSpec {
	if status.DeployMode == "" {
		return spec
	}
	mode := status.DeployMode
	if mode == "" {
		mode = v1beta1.DeployModeLocal
	}
	spec.DeployMode = &mode
	return spec
}

func applyDeploymentTargetStatus(w *v1beta1.Worker, m MemberContext) {
	w.Status.DeployMode = m.DeployMode
}

func workerSpecDeploymentMode(spec v1beta1.WorkerSpec) string {
	mode := v1beta1.DeployModeLocal
	if spec.DeployMode != nil && *spec.DeployMode != "" {
		mode = *spec.DeployMode
	}
	return mode
}

func agentResourcesToBackend(resources *v1beta1.AgentResourceRequirements) *backend.ResourceRequirements {
	if resources == nil ||
		(resources.Requests.CPU == "" &&
			resources.Requests.Memory == "" &&
			resources.Limits.CPU == "" &&
			resources.Limits.Memory == "") {
		return nil
	}
	return &backend.ResourceRequirements{
		CPURequest:    resources.Requests.CPU,
		CPULimit:      resources.Limits.CPU,
		MemoryRequest: resources.Requests.Memory,
		MemoryLimit:   resources.Limits.Memory,
	}
}

func mergeBackendResourceRequirements(defaults, override *backend.ResourceRequirements) *backend.ResourceRequirements {
	if override == nil {
		return defaults
	}
	if defaults == nil {
		return override
	}
	merged := *defaults
	if override.CPURequest != "" {
		merged.CPURequest = override.CPURequest
	}
	if override.CPULimit != "" {
		merged.CPULimit = override.CPULimit
	}
	if override.MemoryRequest != "" {
		merged.MemoryRequest = override.MemoryRequest
	}
	if override.MemoryLimit != "" {
		merged.MemoryLimit = override.MemoryLimit
	}
	return &merged
}

// workerMemberContext translates a Worker CR into a MemberContext for the
// shared member reconcile helpers. WorkerReconciler always produces a
// standalone context — team semantics are injected externally by
// TeamReconciler via Matrix Room invite and MinIO AGENTS.MD, never via
// Worker CR annotations.
//
// PodLabels are built by layering four sources low-to-high: ConfigMap-based
// pod template (added downstream by ApplyPodTemplate), the CR's
// metadata.labels, the CR's spec.labels, and the controller-forced system
// labels (controller name and member role). Controller-forced keys
// deliberately come last so anything the user writes that collides (e.g.
// `agentteams.io/controller`) is silently overridden rather than rejected.
func (r *WorkerReconciler) workerMemberContext(w *v1beta1.Worker) MemberContext {
	return r.workerMemberContextWithSpec(w, w.Spec, nil, "", nil)
}

func workerPodHash(spec v1beta1.WorkerSpec, runtime, backendRuntime string, resources *v1beta1.AgentResourceRequirements, teamLlmTuning map[string]string) string {
	hashSpec := workerSpecWithEffectiveBackendRuntimeForHash(spec, backendRuntime)
	return hashAppliedWorkerSpecForRuntimeAndResources(hashSpecWithLlmTuningDefaults(hashSpec, teamLlmTuning), runtime, resources)
}

func workerTeamPodHash(specHash, team string, role MemberRole) string {
	h := fnv.New64a()
	data, _ := json.Marshal([]string{specHash, team, role.String()})
	_, _ = h.Write(data)
	return fmt.Sprintf("%x", h.Sum64())
}

// workerOperatorPermissionHash folds the owning team admin's operator
// permission level into the applied spec hash so a permissionLevel change
// converges through container recreation. A zero level (no owning team admin
// resolved) leaves the hash untouched.
func workerOperatorPermissionHash(specHash string, operatorPermissionLevel int) string {
	if operatorPermissionLevel == 0 {
		return specHash
	}
	h := fnv.New64a()
	data, _ := json.Marshal([]any{specHash, operatorPermissionLevel})
	_, _ = h.Write(data)
	return fmt.Sprintf("%x", h.Sum64())
}

func workerCanApplySkillUpdate(status v1beta1.WorkerStatus, skillBaseHash string) bool {
	return status.SpecHash != "" && status.SkillHotReloadSpecHash == status.SpecHash &&
		skillBaseHash != "" && status.SkillHotReloadBaseHash == skillBaseHash
}

// teamLlmTuning is the owning team's startup-only LLM tuning defaults
// (QWENPAW_LLM_* env keys), resolved by the caller. It feeds two consumers
// with the same effective values: the pod spec hash (merged in, so a change
// recreates the container) and the container env projection (via
// MemberContext.TeamLlmTuning / resolveLlmTuningEnv).
func (r *WorkerReconciler) workerMemberContextWithSpec(w *v1beta1.Worker, spec v1beta1.WorkerSpec, resourceSpec *v1beta1.AgentResourceRequirements, updateStrategy string, teamLlmTuning map[string]string) MemberContext {
	runtimeName := spec.EffectiveWorkerName(w.Name)
	effectiveRuntime := backend.ResolveRuntime(spec.DeploymentRuntime(), r.DefaultRuntime)
	backendRuntime := spec.GetBackendRuntime()
	if backendRuntime == "" {
		backendRuntime = r.DefaultBackendRuntime
	}
	appliedSpecHash := workerPodHash(spec, effectiveRuntime, backendRuntime, resourceSpec, teamLlmTuning)
	// Only pod-affecting fields trigger recreation. A Worker without a recorded
	// spec hash follows the normal create path and records it after success.
	specChanged := w.Status.SpecHash != "" && w.Status.SpecHash != appliedSpecHash

	// Cross-cluster deployment fields.
	deployMode := v1beta1.DeployModeLocal
	if spec.DeployMode != nil {
		deployMode = *spec.DeployMode
	}
	var serviceEnabled bool
	if spec.ServiceEnabled != nil {
		serviceEnabled = *spec.ServiceEnabled
	}

	systemLabels := map[string]string{
		v1beta1.LabelController: r.ControllerName,
		v1beta1.LabelRole:       RoleStandalone.String(),
	}
	return MemberContext{
		Name:               w.Name,
		RuntimeName:        runtimeName,
		Namespace:          w.Namespace,
		Role:               RoleStandalone,
		Spec:               spec,
		TeamLlmTuning:      teamLlmTuning,
		Generation:         w.Generation,
		ObservedGeneration: w.Status.ObservedGeneration,
		PodLabels: mergeLabels(
			w.ObjectMeta.Labels,
			spec.Labels,
			systemLabels,
		),
		// SpecChanged is gated on ObservedGeneration > 0 so brand-new
		// Workers go through StatusNotFound create instead of a transient
		// spec-change delete. CurrentSpecHash lets sandbox read managerConfig live
		// annotations only when Worker.status.specHash is empty.
		SpecChanged:          specChanged,
		AppliedSpecHash:      appliedSpecHash,
		CurrentSpecHash:      w.Status.SpecHash,
		IsUpdate:             w.Status.Phase != "" && w.Status.Phase != "Pending" && w.Status.Phase != "Failed",
		ExistingMatrixUserID: w.Status.MatrixUserID,
		ExistingRoomID:       w.Status.RoomID,
		CurrentExposedPorts:  w.Status.ExposedPorts,
		Owner:                w,
		DeployMode:           deployMode,
		ServiceEnabled:       serviceEnabled,
		Resources:            agentResourcesToBackend(resourceSpec),
		BackendRuntime:       backendRuntime,
		StatusBackendRuntime: w.Status.BackendRuntime,
	}
}

// applyMemberStateToWorker copies runtime state into Worker.Status fields.
// Phase, ObservedGeneration, Message are owned by the deferred patch in
// Reconcile; this helper only touches infra/runtime fields.
func applyMemberStateToWorker(w *v1beta1.Worker, state *MemberState) {
	if state == nil {
		return
	}
	if state.MatrixUserID != "" {
		w.Status.MatrixUserID = state.MatrixUserID
	}
	if state.RoomID != "" {
		w.Status.RoomID = state.RoomID
	}
	if state.ContainerState != "" {
		w.Status.ContainerState = state.ContainerState
	}
	if state.ExposedPorts != nil || len(w.Spec.Expose) == 0 {
		w.Status.ExposedPorts = state.ExposedPorts
	}
	if state.BackendRuntime != "" {
		w.Status.BackendRuntime = state.BackendRuntime
	}
}

// reconcileWorkerSvcLabel adds or removes the worker Service name
// label on the Worker CR. Returns true if the label set was modified.
func reconcileWorkerSvcLabel(w *v1beta1.Worker, svcName string) bool {
	if svcName != "" {
		if w.Labels == nil {
			w.Labels = make(map[string]string)
		}
		if w.Labels[v1beta1.LabelWorkerSvcName] == svcName {
			return false
		}
		w.Labels[v1beta1.LabelWorkerSvcName] = svcName
		return true
	}
	// Service disabled/removed — delete label if present.
	if _, exists := w.Labels[v1beta1.LabelWorkerSvcName]; !exists {
		return false
	}
	delete(w.Labels, v1beta1.LabelWorkerSvcName)
	return true
}

// computeWorkerPhase determines the Worker status phase from the reconcile
// outcome. Delegates to the shared computeMemberPhase function.
func computeWorkerPhase(w *v1beta1.Worker, containerState string, reconcileErr error) string {
	return computeMemberPhase(w.Status.Phase, w.Status.MatrixUserID, w.Spec.DesiredState(), containerState, reconcileErr)
}

func (r *WorkerReconciler) SetupWithManager(mgr ctrl.Manager) (controller.Controller, error) {
	bldr := ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.Worker{})

	// Enqueue every visible Worker on Human changes, including revocations:
	// the new Human object alone no longer names a removed grant.
	bldr = bldr.Watches(&v1beta1.Human{}, handler.EnqueueRequestsFromMapFunc(r.humanToWorkerRequests))

	// Team updates can change a running Worker's role without editing its spec.
	// The handler maps both versions on update, including removed members.
	bldr = bldr.Watches(&v1beta1.Team{}, handler.EnqueueRequestsFromMapFunc(teamWorkerRequests),
		builder.WithPredicates(predicate.GenerationChangedPredicate{}))

	if r.Backend != nil {
		ctx := context.Background()
		// Watch Pods when the K8s ("pod") backend is registered & available.
		if wb, _ := r.Backend.GetBackendForType(ctx, v1beta1.BackendRuntimePod); wb != nil {
			bldr = bldr.Watches(
				&corev1.Pod{},
				handler.EnqueueRequestsFromMapFunc(WorkerPodMapFunc("")),
				builder.WithPredicates(PodLifecyclePredicates(v1beta1.LabelWorker, r.ControllerName)),
			)
		}
		// Watch Sandbox CRs and transient SandboxClaim CRs when the sandbox
		// backend is registered & available.
		if wb, _ := r.Backend.GetBackendForType(ctx, v1beta1.BackendRuntimeSandbox); wb != nil {
			if sb, ok := wb.(*backend.SandboxBackend); ok {
				bldr = bldr.Watches(
					sb.WatchObject(),
					handler.EnqueueRequestsFromMapFunc(WorkerPodMapFunc("")),
					builder.WithPredicates(SandboxLifecyclePredicates(v1beta1.LabelWorker, r.ControllerName)),
				)
				bldr = bldr.Watches(
					sb.ClaimWatchObject(),
					handler.EnqueueRequestsFromMapFunc(WorkerPodMapFunc("")),
					builder.WithPredicates(SandboxLifecyclePredicates(v1beta1.LabelWorker, r.ControllerName)),
				)
			}
		}
		// Docker / embedded mode has no watch source; reconciles for those
		// deployments are time-driven by RequeueAfter.
	}

	return bldr.Build(r)
}

func teamWorkerRequests(_ context.Context, obj client.Object) []reconcile.Request {
	team := obj.(*v1beta1.Team)
	requests := make([]reconcile.Request, 0, len(team.Spec.WorkerMembers))
	for _, member := range team.Spec.WorkerMembers {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{
			Namespace: team.Namespace,
			Name:      member.Name,
		}})
	}
	return requests
}

// WorkerPodMapFunc returns a MapFunc for routing Pod events to Worker reconcile
// requests. If namespace is non-empty, it overrides obj.GetNamespace() — used
// for remote clusters where Pod namespace != CR namespace.
func WorkerPodMapFunc(namespace string) handler.MapFunc {
	return func(_ context.Context, obj client.Object) []reconcile.Request {
		workerName := obj.GetLabels()[v1beta1.LabelWorker]
		if workerName == "" {
			return nil
		}
		ns := namespace
		if ns == "" {
			ns = obj.GetNamespace()
		}
		return []reconcile.Request{
			{NamespacedName: client.ObjectKey{
				Name:      workerName,
				Namespace: ns,
			}},
		}
	}
}

// hashAppliedWorkerSpec computes a fnv64a hash of the WorkerSpec with selected
// config-only, lifecycle/policy-only, and service-only fields zeroed out. This
// captures only spec fields that should trigger container recreation when
// changed.
//
// Current standard-runtime coverage (fnv64a over json.Marshal with excluded
// fields zeroed):
//
//	ModelProvider, Runtime, Image, WorkerName, Identity, Soul,
//	Agents, Skills, RemoteSkills, Package, ChannelPolicy, ContainerManaged,
//	DeployMode, BackendRuntime, Labels, Env, Volumes, Mounts.
//
// Excluded (do not trigger pod recreation):
//
//	Model, McpServers — config-only (consumed by ReconcileMemberConfig)
//	AccessEntries — permission-only (resolved by credential issuance)
//	AgentIdentity, CredentialBindings — runtime credential config
//	State, IdleTimeout — lifecycle/policy
//	ServiceEnabled, Expose — service-only (consumed by ReconcileMemberService)
//
// Consumed by workerMemberContext to populate MemberContext.AppliedSpecHash,
// which owning reconcilers write to status.specHash after a successful
// reconcile. Sandbox resources no longer store this hash.
func hashAppliedWorkerSpec(spec v1beta1.WorkerSpec) string {
	spec.LlmHeartbeatEnabled = nil // config-only: applied by the running Harness
	spec.Model = ""                // config-only: applied by the running Harness/runtime.yaml
	spec.McpServers = nil          // config-only: written to mcporter/runtime config
	spec.AccessEntries = nil       // permission-only: resolved when credentials are issued
	spec.AgentIdentity = nil       // config-only: written to runtime.yaml
	spec.CredentialBindings = nil
	spec.State = nil          // exclude lifecycle state from hash
	spec.IdleTimeout = ""     // exclude controller-side autosleep policy from hash
	spec.ServiceEnabled = nil // service-only: does not affect pod
	spec.Expose = nil         // service-only: does not affect pod
	layoutVersion := workerDepsLayoutHashVersion(spec)
	if layoutVersion == "" {
		buf, err := json.Marshal(spec)
		if err != nil {
			return ""
		}
		h := fnv.New64a()
		_, _ = h.Write(buf)
		return fmt.Sprintf("%x", h.Sum64())
	}
	payload := struct {
		Spec             v1beta1.WorkerSpec `json:"spec"`
		WorkerDepsLayout string             `json:"workerDepsLayout,omitempty"`
	}{
		Spec:             spec,
		WorkerDepsLayout: layoutVersion,
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	h := fnv.New64a()
	_, _ = h.Write(buf)
	return fmt.Sprintf("%x", h.Sum64())
}

func hashAppliedWorkerSpecForRuntime(spec v1beta1.WorkerSpec, runtime string) string {
	if backend.UsesMemberRuntimeConfig(runtime) {
		if spec.DeploymentRuntime() == "" {
			spec.Runtime = runtime
		}
		return hashMemberRuntimePodSpec(spec)
	}
	return hashAppliedWorkerSpec(spec)
}

func hashAppliedWorkerSpecForRuntimeAndResources(spec v1beta1.WorkerSpec, runtime string, resources *v1beta1.AgentResourceRequirements) string {
	if backend.UsesMemberRuntimeConfig(runtime) {
		if spec.DeploymentRuntime() == "" {
			spec.Runtime = runtime
		}
		return hashMemberRuntimePodSpecWithResources(spec, resources)
	}
	if resources == nil {
		return hashAppliedWorkerSpec(spec)
	}
	spec.Model = ""           // config-only: applied by the running Harness/runtime.yaml
	spec.SubagentModel = ""   // config-only: hot-applied via model-settings (#1292), no restart
	spec.McpServers = nil     // config-only: written to mcporter/runtime config
	spec.AccessEntries = nil  // permission-only: resolved when credentials are issued
	spec.State = nil          // exclude lifecycle state from hash
	spec.IdleTimeout = ""     // exclude controller-side autosleep policy
	spec.ServiceEnabled = nil // service-only: does not affect pod
	spec.Expose = nil         // service-only: does not affect pod
	spec.Resources = nil
	payload := struct {
		Spec             v1beta1.WorkerSpec                 `json:"spec"`
		Resources        *v1beta1.AgentResourceRequirements `json:"resources,omitempty"`
		WorkerDepsLayout string                             `json:"workerDepsLayout,omitempty"`
	}{
		Spec:             spec,
		Resources:        resources,
		WorkerDepsLayout: workerDepsLayoutHashVersion(spec),
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	h := fnv.New64a()
	_, _ = h.Write(buf)
	return fmt.Sprintf("%x", h.Sum64())
}

func workerSpecWithEffectiveBackendRuntimeForHash(spec v1beta1.WorkerSpec, backendRuntime string) v1beta1.WorkerSpec {
	if spec.BackendRuntime == nil && backendRuntime != "" {
		spec.BackendRuntime = &backendRuntime
	}
	return spec
}

// hashSpecWithLlmTuningDefaults returns spec with the startup-only LLM
// tuning fields set to their effective values (worker explicit value over
// team default, per key). The result is fed to the container-recreation
// hash so it covers exactly the values resolveLlmTuningEnv projects into
// the container env — a change to either side recreates the container.
// An empty teamLlmTuning leaves the spec untouched (no copy).
func hashSpecWithLlmTuningDefaults(spec v1beta1.WorkerSpec, teamLlmTuning map[string]string) v1beta1.WorkerSpec {
	if len(teamLlmTuning) == 0 {
		return spec
	}
	for _, k := range llmTuningEnvSpecs {
		if k.get(spec) != "" {
			continue
		}
		if v := teamLlmTuning[k.envKey]; v != "" {
			k.set(&spec, v)
		}
	}
	return spec
}

func hashMemberRuntimePodSpec(spec v1beta1.WorkerSpec) string {
	return hashMemberRuntimePodSpecWithResources(spec, nil)
}

func hashMemberRuntimePodSpecWithResources(spec v1beta1.WorkerSpec, resources *v1beta1.AgentResourceRequirements) string {
	type memberRuntimePodSpec struct {
		Runtime           string                             `json:"runtime,omitempty"`
		Image             string                             `json:"image,omitempty"`
		WorkerName        string                             `json:"workerName,omitempty"`
		ContainerManaged  *bool                              `json:"containerManaged,omitempty"`
		DeployMode        *string                            `json:"deployMode,omitempty"`
		BackendRuntime    *string                            `json:"backendRuntime,omitempty"`
		Resources         *v1beta1.AgentResourceRequirements `json:"resources,omitempty"`
		SecureEnvRevision string                             `json:"secureEnvRevision,omitempty"`
		Env               map[string]string                  `json:"env,omitempty"`
		Labels            map[string]string                  `json:"labels,omitempty"`
		Volumes           []v1beta1.WorkerVolumeSpec         `json:"volumes,omitempty"`
		Mounts            []v1beta1.WorkerMountSpec          `json:"mounts,omitempty"`
		// Effective startup-only LLM tuning (worker value over team
		// default, merged by the caller before hashing). These are
		// projected into the container env, so any change must recreate
		// the container. The two hot stream-timeout fields are
		// deliberately absent: they are hot-applied via the QwenPaw envs
		// API without a restart.
		LlmMaxRetries      string `json:"llmMaxRetries,omitempty"`
		LlmBackoffBase     string `json:"llmBackoffBase,omitempty"`
		LlmBackoffCap      string `json:"llmBackoffCap,omitempty"`
		LlmMaxConcurrent   string `json:"llmMaxConcurrent,omitempty"`
		LlmMaxQpm          string `json:"llmMaxQpm,omitempty"`
		LlmRateLimitPause  string `json:"llmRateLimitPause,omitempty"`
		LlmRateLimitJitter string `json:"llmRateLimitJitter,omitempty"`
		LlmAcquireTimeout  string `json:"llmAcquireTimeout,omitempty"`
		WorkerDepsLayout   string `json:"workerDepsLayout,omitempty"`
	}
	payload := memberRuntimePodSpec{
		Runtime:            spec.DeploymentRuntime(),
		Image:              spec.Image,
		WorkerName:         spec.WorkerName,
		ContainerManaged:   spec.ContainerManaged,
		DeployMode:         spec.DeployMode,
		BackendRuntime:     spec.BackendRuntime,
		Resources:          resources,
		SecureEnvRevision:  spec.SecureEnvRevision,
		Env:                spec.Env,
		Labels:             spec.Labels,
		Volumes:            spec.Volumes,
		Mounts:             spec.Mounts,
		LlmMaxRetries:      spec.LlmMaxRetries,
		LlmBackoffBase:     spec.LlmBackoffBase,
		LlmBackoffCap:      spec.LlmBackoffCap,
		LlmMaxConcurrent:   spec.LlmMaxConcurrent,
		LlmMaxQpm:          spec.LlmMaxQpm,
		LlmRateLimitPause:  spec.LlmRateLimitPause,
		LlmRateLimitJitter: spec.LlmRateLimitJitter,
		LlmAcquireTimeout:  spec.LlmAcquireTimeout,
		WorkerDepsLayout:   workerDepsLayoutHashVersion(spec),
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	h := fnv.New64a()
	_, _ = h.Write(buf)
	return fmt.Sprintf("%x", h.Sum64())
}

func workerDepsLayoutHashVersion(spec v1beta1.WorkerSpec) string {
	if len(spec.Volumes) > 0 || len(spec.Mounts) > 0 {
		return workerDepsLayoutVersion
	}
	return workerDepsLayoutVersionForBackendRuntime(spec.GetBackendRuntime())
}

func workerDepsLayoutVersionForBackendRuntime(backendRuntime string) string {
	switch backendRuntime {
	case v1beta1.BackendRuntimeSandbox:
		return workerDepsLayoutVersion
	default:
		return ""
	}
}

// PodLifecyclePredicates filters Pod events to only trigger reconciliation on
// create, delete, or relevant status transitions. A pod is considered "ours" only when
// it carries both:
//
//   - labelKey (one of the AgentTeams identity labels) with a non-empty
//     value — identifying which CR
//     kind owns the pod.
//   - agentteams.io/controller == controllerName — identifying which controller
//     instance owns the pod.
//
// The controller filter is defense-in-depth against the informer cache label
// selector configured in app.startInCluster (opts.Cache.ByObject for Pods).
// If a future watch source is wired without that cache filter, this predicate
// still prevents cross-instance reconcile when two agentteams-controller
// releases share a namespace.
func PodLifecyclePredicates(labelKey, controllerName string) predicate.Predicate {
	matches := func(obj client.Object) bool {
		l := obj.GetLabels()
		return l[labelKey] != "" && l[v1beta1.LabelController] == controllerName
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return matches(e.Object)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return matches(e.Object)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			if !matches(e.ObjectNew) {
				return false
			}
			oldPod, ok1 := e.ObjectOld.(*corev1.Pod)
			newPod, ok2 := e.ObjectNew.(*corev1.Pod)
			if !ok1 || !ok2 {
				return true
			}
			return podLifecycleSignal(oldPod) != podLifecycleSignal(newPod)
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return false
		},
	}
}

func podLifecycleSignal(pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	return strings.Join([]string{
		string(pod.Status.Phase),
		podReadyConditionSignal(pod.Status.Conditions),
		podContainerStatusesSignal(pod.Status.InitContainerStatuses),
		podContainerStatusesSignal(pod.Status.ContainerStatuses),
	}, "\n")
}

func podReadyConditionSignal(conditions []corev1.PodCondition) string {
	for i := range conditions {
		cond := conditions[i]
		if cond.Type == corev1.PodReady {
			return fmt.Sprintf("%s|%s|%s", cond.Status, cond.Reason, cond.Message)
		}
	}
	return ""
}

func podContainerStatusesSignal(statuses []corev1.ContainerStatus) string {
	if len(statuses) == 0 {
		return ""
	}
	parts := make([]string, 0, len(statuses))
	for i := range statuses {
		cs := statuses[i]
		state, reason, message := "unknown", "", ""
		switch {
		case cs.State.Waiting != nil:
			state = "waiting"
			reason = cs.State.Waiting.Reason
			message = cs.State.Waiting.Message
		case cs.State.Running != nil:
			state = "running"
		case cs.State.Terminated != nil:
			state = "terminated"
			reason = cs.State.Terminated.Reason
			message = cs.State.Terminated.Message
		}
		parts = append(parts, fmt.Sprintf("%s|%s|%s|%s|%t", cs.Name, state, reason, message, cs.Ready))
	}
	sort.Strings(parts)
	return strings.Join(parts, "\n")
}

// SandboxLifecyclePredicates filters Sandbox CR events to only trigger
// reconciliation on create, delete, or .status.phase transitions.
// A sandbox is considered "ours" only when it carries both the given labelKey
// with a non-empty value and agentteams.io/controller == controllerName.
func SandboxLifecyclePredicates(labelKey, controllerName string) predicate.Predicate {
	matches := func(obj client.Object) bool {
		l := obj.GetLabels()
		return l[labelKey] != "" && l[v1beta1.LabelController] == controllerName
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return matches(e.Object)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return matches(e.Object)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			if !matches(e.ObjectNew) {
				return false
			}
			// For unstructured objects, compare .status.phase string.
			oldPhase := extractUnstructuredPhase(e.ObjectOld)
			newPhase := extractUnstructuredPhase(e.ObjectNew)
			if oldPhase != newPhase {
				return true
			}
			// Also reconcile when the Ready condition status flips, since
			// remote sandbox backends may surface pod failures via
			// .status.conditions[type=Ready] without changing .status.phase.
			oldReady := extractUnstructuredReadyCondition(e.ObjectOld)
			newReady := extractUnstructuredReadyCondition(e.ObjectNew)
			return oldReady != newReady
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return false
		},
	}
}

// extractUnstructuredPhase reads .status.phase from an unstructured object.
func extractUnstructuredPhase(obj client.Object) string {
	u, ok := obj.(interface {
		UnstructuredContent() map[string]interface{}
	})
	if !ok {
		return ""
	}
	content := u.UnstructuredContent()
	status, ok := content["status"].(map[string]interface{})
	if !ok {
		return ""
	}
	phase, _ := status["phase"].(string)
	return phase
}

// extractUnstructuredReadyCondition reads the status value of the
// .status.conditions[type=Ready] entry from an unstructured object.
// Returns an empty string when the object is not unstructured, has no
// conditions, or has no Ready condition. This keeps old/new comparisons
// stable so missing conditions do not falsely trigger reconciliation.
func extractUnstructuredReadyCondition(obj client.Object) string {
	u, ok := obj.(interface {
		UnstructuredContent() map[string]interface{}
	})
	if !ok {
		return ""
	}
	content := u.UnstructuredContent()
	status, ok := content["status"].(map[string]interface{})
	if !ok {
		return ""
	}
	conditions, ok := status["conditions"].([]interface{})
	if !ok {
		return ""
	}
	for _, c := range conditions {
		cond, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		condType, _ := cond["type"].(string)
		if condType != "Ready" {
			continue
		}
		condStatus, _ := cond["status"].(string)
		return condStatus
	}
	return ""
}

// --- Package-level helpers ---

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
