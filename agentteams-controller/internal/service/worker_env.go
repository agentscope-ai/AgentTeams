package service

import (
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/config"
)

const (
	// WorkerConsolePortEnv carries the worker qwenpaw console port in the
	// container environment.
	WorkerConsolePortEnv = "AGENTTEAMS_CONSOLE_PORT"
	// WorkerConsolePortDefault is the system-defined console port.
	// WorkerEnvBuilder.Build always defines this key in the system env, so
	// the system-wins user-env merge discards any conflicting user value:
	// the container always listens on this port.
	WorkerConsolePortDefault = "8088"
	// HarnessWorkspaceDirEnv pins the per-agent harness workspace root for
	// the TeamHarness plugin. The controller injects it as a system env
	// (Worker.spec.env cannot override it: system-wins merge). An operator
	// overrides the base with the controller-side
	// AGENTTEAMS_HARNESS_WORKSPACE_BASE_DIR / AGENTTEAMS_AGENT_FS_DIR.
	HarnessWorkspaceDirEnv = "AGENTTEAMS_HARNESS_WORKSPACE_DIR"
	// ManagerWorkspaceDir is the Manager container's HOME and harness root.
	// The host bind is AGENTTEAMS_WORKSPACE_DIR (embedded mode); the
	// container path itself is fixed.
	ManagerWorkspaceDir = "/root/manager-workspace"
)

// WorkerEnvBuilder constructs environment variable maps for worker containers.
// Configuration defaults are injected at construction time rather than read
// from os.Getenv at call time, keeping the service layer test-friendly.
type WorkerEnvBuilder struct {
	defaults config.WorkerEnvDefaults
}

func NewWorkerEnvBuilder(defaults config.WorkerEnvDefaults) *WorkerEnvBuilder {
	return &WorkerEnvBuilder{defaults: defaults}
}

// harnessWorkspaceBase returns the base directory for per-worker harness
// roots: the configured WorkerEnvDefaults.HarnessWorkspaceBaseDir, defaulting
// to the historical /root/agentteams-fs/agents layout.
func (b *WorkerEnvBuilder) harnessWorkspaceBase() string {
	base := strings.TrimRight(strings.TrimSpace(b.defaults.HarnessWorkspaceBaseDir), "/")
	if base == "" {
		return config.DefaultHarnessWorkspaceBaseDir
	}
	return base
}

// workerHarnessRoot is the per-agent harness root for workerName under the
// configured base; it matches the worker HOME/WorkingDir layout.
func (b *WorkerEnvBuilder) workerHarnessRoot(workerName string) string {
	base := b.harnessWorkspaceBase()
	if workerName == "" {
		return base
	}
	return base + "/" + workerName
}

// Build returns the env map for a worker container, merging per-worker
// credentials with cluster-wide defaults.
func (b *WorkerEnvBuilder) Build(workerName string, prov *WorkerProvisionResult) map[string]string {
	home := b.workerHarnessRoot(workerName)
	env := map[string]string{
		"AGENTTEAMS_WORKER_NAME":         workerName,
		"AGENTTEAMS_WORKER_GATEWAY_KEY":  prov.GatewayKey,
		"AGENTTEAMS_WORKER_MATRIX_TOKEN": prov.MatrixToken,
		"AGENTTEAMS_WORKER_ROOM_ID":      prov.RoomID,
		"AGENTTEAMS_FS_ACCESS_KEY":       workerName,
		"AGENTTEAMS_FS_SECRET_KEY":       prov.MinIOPassword,
		"OPENCLAW_DISABLE_BONJOUR":       "1",
		"OPENCLAW_MDNS_HOSTNAME":         "agentteams-w-" + workerName,
		WorkerConsolePortEnv:             WorkerConsolePortDefault,
		"HOME":                           home,
		HarnessWorkspaceDirEnv:           home,
	}
	if b.harnessWorkspaceBase() != config.DefaultHarnessWorkspaceBaseDir {
		// Relocating the base must move the runtime home too: worker
		// entrypoints derive WORKER_HOME from AGENTTEAMS_WORKER_HOME (their
		// default is the historical /root/agentteams-fs/agents/<name>).
		// Inject it only for an override so default deployments keep the
		// existing Worker.spec.env override of the home (the reconciler then
		// re-aligns the harness root with that home).
		env["AGENTTEAMS_WORKER_HOME"] = home
	}

	b.applyClusterDefaults(env)
	return env
}

// OverridesNPMRegistry checks only the deployment registry, since npm reads
// its configuration keys case-insensitively even on case-sensitive systems.
func OverridesNPMRegistry(key, deploymentRegistry string) bool {
	return deploymentRegistry != "" && strings.EqualFold(key, "NPM_CONFIG_REGISTRY")
}

// MergeUserEnv applies system-wins merge of user-declared env vars into
// sysEnv: any key already present in sysEnv keeps the system value and the
// user's value is discarded (returned in the result). sysEnv is mutated in
// place and must be non-nil when userEnv is non-empty. This is the single
// shared merge implementation — the reconciler (via mergeUserEnv) and
// server-side address resolution (via EffectiveWorkerConsolePort) must use
// the same semantics or proxy and container diverge.
func MergeUserEnv(sysEnv, userEnv map[string]string) (ignored []string) {
	registry := sysEnv["NPM_CONFIG_REGISTRY"]
	for k, v := range userEnv {
		if _, taken := sysEnv[k]; taken || OverridesNPMRegistry(k, registry) {
			ignored = append(ignored, k)
			continue
		}
		sysEnv[k] = v
	}
	return ignored
}

// EffectiveWorkerConsolePort resolves the port the worker container actually
// listens on, mirroring the container-creation env chain (WorkerEnvBuilder
// system env + system-wins user-env merge). The system env always defines
// the console-port key, so a conflicting Worker.spec.env value is discarded
// — callers resolving upstream worker addresses must use this (not the raw
// spec.env) to stay aligned with the docker backend.
func EffectiveWorkerConsolePort(userEnv map[string]string) string {
	sysEnv := map[string]string{WorkerConsolePortEnv: WorkerConsolePortDefault}
	MergeUserEnv(sysEnv, userEnv)
	return sysEnv[WorkerConsolePortEnv]
}

// BuildManager returns the env map for a Manager container.
func (b *WorkerEnvBuilder) BuildManager(managerName string, prov *ManagerProvisionResult, spec v1beta1.ManagerSpec) map[string]string {
	runtime := b.defaults.Runtime
	if runtime == "" {
		runtime = "k8s"
	}

	env := map[string]string{
		"AGENTTEAMS_MANAGER_NAME":        managerName,
		"AGENTTEAMS_MANAGER_GATEWAY_KEY": prov.GatewayKey,
		// In AS mode MatrixPassword is empty; set a placeholder so the
		// entrypoint's :? validation passes. The password is never used
		// for login in AS mode (token obtained via AS login instead).
		"AGENTTEAMS_MANAGER_PASSWORD": valueOrPlaceholder(prov.MatrixPassword),
		// Pre-inject the Matrix access token so the Manager entrypoint can
		// skip password-based login. Required in AppService mode (no password)
		// and beneficial in legacy mode (avoids a redundant login round-trip).
		"AGENTTEAMS_MANAGER_MATRIX_TOKEN": prov.MatrixToken,
		"AGENTTEAMS_FS_ACCESS_KEY":        managerName,
		"AGENTTEAMS_FS_SECRET_KEY":        prov.MinIOPassword,
		"OPENCLAW_DISABLE_BONJOUR":        "1",
		"OPENCLAW_MDNS_HOSTNAME":          "agentteams-manager",
		"HOME":                            ManagerWorkspaceDir,
		HarnessWorkspaceDirEnv:            ManagerWorkspaceDir,
		"AGENTTEAMS_RUNTIME":              runtime,
	}

	if spec.Model != "" {
		env["AGENTTEAMS_DEFAULT_MODEL"] = spec.Model
	}
	if spec.Runtime != "" {
		env["AGENTTEAMS_MANAGER_RUNTIME"] = spec.Runtime
	}
	env["AGENTTEAMS_AGENT_ROLE"] = "manager"
	env["AGENTTEAMS_WORKER_ROLE"] = "manager"
	env["AGENTTEAMS_WORKER_NAME"] = "manager"
	env["AGENTTEAMS_WORKER_CR_NAME"] = managerName
	env["AGENTTEAMS_WORKER_HOME"] = ManagerWorkspaceDir
	env["AGENTTEAMS_WORKER_MATRIX_TOKEN"] = prov.MatrixToken
	env["AGENTTEAMS_WORKER_GATEWAY_KEY"] = prov.GatewayKey
	env["AGENTTEAMS_WORKER_ROOM_ID"] = prov.RoomID
	if port := ManagerConsolePort(spec.Runtime); port != WorkerConsolePortDefault {
		env[WorkerConsolePortEnv] = port
	}
	if b.defaults.DefaultWorkerRuntime != "" {
		env["AGENTTEAMS_DEFAULT_WORKER_RUNTIME"] = b.defaults.DefaultWorkerRuntime
	}

	cfg := spec.Config
	if cfg.HeartbeatInterval != "" {
		env["AGENTTEAMS_MANAGER_HEARTBEAT_INTERVAL"] = cfg.HeartbeatInterval
	}
	if cfg.WorkerIdleTimeout != "" {
		env["AGENTTEAMS_MANAGER_WORKER_IDLE_TIMEOUT"] = cfg.WorkerIdleTimeout
	}
	if cfg.NotifyChannel != "" {
		env["AGENTTEAMS_MANAGER_NOTIFY_CHANNEL"] = cfg.NotifyChannel
	}

	b.applyClusterDefaults(env)
	return env
}

func (b *WorkerEnvBuilder) applyClusterDefaults(env map[string]string) {
	for k, v := range map[string]string{
		"AGENTTEAMS_ADMIN_USER":       b.defaults.AdminUser,
		"AGENTTEAMS_MATRIX_DOMAIN":    b.defaults.MatrixDomain,
		"AGENTTEAMS_FS_ENDPOINT":      b.defaults.FSEndpoint,
		"AGENTTEAMS_FS_BUCKET":        b.defaults.FSBucket,
		"AGENTTEAMS_STORAGE_PREFIX":   b.defaults.StoragePrefix,
		"AGENTTEAMS_STORAGE_PROVIDER": b.defaults.StorageProvider,
		"AGENTTEAMS_CONTROLLER_URL":   b.defaults.ControllerURL,
		"AGENTTEAMS_AI_GATEWAY_URL":   b.defaults.AIGatewayURL,
		"AGENTTEAMS_MATRIX_URL":       b.defaults.MatrixURL,
	} {
		if v != "" {
			env[k] = v
		}
	}
	if b.defaults.KernelTaskForge {
		env["AGENTTEAMS_KERNEL_TASKFORGE"] = "1"
	}

	// YOLO mode: when the controller was started with AGENTTEAMS_YOLO=1, propagate
	// it to every manager and worker container it provisions so the agent's
	// auto-confirm path triggers reliably (otherwise an agent without this
	// signal will block on confirmation prompts during integration tests).
	if b.defaults.YoloMode {
		env["AGENTTEAMS_YOLO"] = "1"
	}

	// Matrix-plugin trace logging: when the controller was started with
	// AGENTTEAMS_MATRIX_DEBUG=1, propagate it to every manager + worker container.
	// The container entrypoints translate it to OPENCLAW_MATRIX_DEBUG=1, which
	// makes openclaw's matrix plugin emit structured INFO-level traces (sync
	// state transitions, room.invite/join, message handler arrival + filter
	// outcomes). Used to debug "worker never joined" / "manager never replied"
	// hangs without rebuilding images.
	if b.defaults.MatrixDebug {
		env["AGENTTEAMS_MATRIX_DEBUG"] = "1"
	}

	// CMS observability configuration
	if b.defaults.CMSTracesEnabled {
		env["AGENTTEAMS_CMS_TRACES_ENABLED"] = "true"
	}
	if b.defaults.CMSMetricsEnabled {
		env["AGENTTEAMS_CMS_METRICS_ENABLED"] = "true"
	}
	if b.defaults.CMSEndpoint != "" {
		env["AGENTTEAMS_CMS_ENDPOINT"] = b.defaults.CMSEndpoint
	}
	if b.defaults.CMSLicenseKey != "" {
		env["AGENTTEAMS_CMS_LICENSE_KEY"] = b.defaults.CMSLicenseKey
	}
	if b.defaults.CMSProject != "" {
		env["AGENTTEAMS_CMS_PROJECT"] = b.defaults.CMSProject
	}
	if b.defaults.CMSWorkspace != "" {
		env["AGENTTEAMS_CMS_WORKSPACE"] = b.defaults.CMSWorkspace
	}
	if b.defaults.SkillsAPIURL != "" {
		env["SKILLS_API_URL"] = b.defaults.SkillsAPIURL
	}
	if b.defaults.NacosAuthType != "" {
		env["NACOS_AUTH_TYPE"] = b.defaults.NacosAuthType
	}
	// Coding CLIs are installed at runtime with npm, after the entrypoint
	// has moved HOME. The image build-time NPM_REGISTRY arg is therefore
	// invisible to those installs; a deployment-level registry reaches
	// both controller-exec installs and the in-worker bridge through the
	// container environment.
	if b.defaults.NPMRegistry != "" {
		env["NPM_CONFIG_REGISTRY"] = b.defaults.NPMRegistry
	}
}

// valueOrPlaceholder returns v if non-empty, otherwise a harmless placeholder.
// Used for env vars that must be present but are unused in certain modes.
func valueOrPlaceholder(v string) string {
	if v != "" {
		return v
	}
	return "as-mode-not-used"
}

// ManagerConsolePort returns the internal console port selected for a Manager runtime.
func ManagerConsolePort(runtime string) string {
	if runtime == "qwenpaw" || runtime == "copaw" {
		return "18799"
	}
	return WorkerConsolePortDefault
}
