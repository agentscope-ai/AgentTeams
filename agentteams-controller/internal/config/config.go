package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/credentials"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

type Config struct {
	// Controller core
	KubeMode        string // "embedded" or "incluster"
	// KineEnabled selects whether the embedded kine/etcd + kube-apiserver
	// stack is started (AGENTTEAMS_KINE, default on). R3-2 P1 adds the
	// switch; the off path is guarded fail-fast until P7 completes the
	// no-kine startup. Unrecognized values keep kine enabled (fail-safe).
	KineEnabled bool
	DataDir         string
	HTTPAddr        string
	MetricsBindAddr string
	ConfigDir       string
	CRDDir          string
	SkillsDir       string
	// Version is the controller version string reported by
	// GET /api/v1/version. It is stamped into the binary at build time
	// (cmd/controller/main.go) and assigned by main before the app
	// starts; it is never read from the environment.
	Version string

	// ResourcePrefix is the tenant-level prefix used to derive Pod/SA/label/
	// session names created by this controller. Default "agentteams-". Set via
	// AGENTTEAMS_RESOURCE_PREFIX to isolate multiple AgentTeams instances that share
	// a K8s namespace (different Helm releases). Downstream names are all
	// derived from this value — see internal/auth.ResourcePrefix for the
	// full list (worker/manager pods, ServiceAccounts, "app" labels, STS
	// session names). Intentionally does NOT cover OPENCLAW_MDNS_HOSTNAME,
	// CMS service name, or install-script hardcoded names.
	ResourcePrefix string
	// ResourceAutoPrefix controls whether controller should auto-derive
	// resource/container prefixes. When false, default agentteams-* prefixes are
	// disabled unless explicit AGENTTEAMS_PROXY_CONTAINER_PREFIX is provided.
	// Set via AGENTTEAMS_RESOURCE_AUTOPREFIX. Default true.
	ResourceAutoPrefix bool

	// Docker proxy (embedded mode only)
	SocketPath      string
	ContainerPrefix string // worker container/pod name prefix; derived from ResourcePrefix when AGENTTEAMS_PROXY_CONTAINER_PREFIX is unset

	// Auth
	AuthAudience               string // SA token audience for TokenReview
	AuthTokenExpirationSeconds int64
	PromptOriginPublicKey      string // Ed25519 public key of the trusted Harness prompt relay
	PromptOriginPrivateKey     string // generated for the embedded signer, never accepted from a Worker

	// Internal API: shared bearer for service→controller calls.
	// Empty disables the /internal/v1 surface entirely.
	InternalToken string
	// ExternalAgentBackend selects the ExternalAgent persistence authority:
	//
	//	"cr"      (default) legacy ExternalAgent CRDs, the rollback path;
	//	"service" res.external_agents through the service internal API. R3
	//	          sets this. If the service is unreachable every EA read/write
	//	          and bt- authentication fails closed; there is no CR fallback.
	//	"auto"    service when AGENTTEAMS_SERVICE_URL and
	//	          AGENTTEAMS_INTERNAL_TOKEN are both set, otherwise cr.
	//
	// The public /api/v1/agents contract (authz, Matrix registration/rooms,
	// join-code minting) stays in the controller in every mode.
	ExternalAgentBackend string
	// AuthBackend selects how the controller authenticates bearer tokens
	// (R3-2 P3 / 0.5b). Parsed from AGENTTEAMS_AUTH_BACKEND:
	//
	//	"auto"    (default) k8s TokenReview when a REST config exists,
	//	          otherwise the service subject-token backend when
	//	          AGENTTEAMS_SERVICE_URL is set. If neither is available
	//	          startup fails (fail-closed); authentication is never
	//	          silently disabled.
	//	"k8s"     K8s SA TokenReview + Matrix + EA binding tokens.
	//	          Requires a REST config.
	//	"service" at1. subject tokens verified by the service
	//	          /internal/v1/identity face (AGENTTEAMS_SERVICE_AUTH_SECRET).
	//	          Requires AGENTTEAMS_SERVICE_URL + AGENTTEAMS_INTERNAL_TOKEN.
	AuthBackend string
	// ReconcileDriverEnabled selects the R3-2 P4 ServiceReconcileDriver:
	// poll GET /internal/v1/reconcile/snapshot and dispatch intents
	// instead of relying on CR watches. Default off (CR watch path);
	// with AGENTTEAMS_KINE=off the driver is the only reconcile event
	// source, so enabling it is required for KINE=off.
	ReconcileDriverEnabled bool
	// ReconcilePollInterval is the driver poll period
	// (AGENTTEAMS_RECONCILE_POLL_INTERVAL, default 15s).
	ReconcilePollInterval time.Duration
	// ResourceProjectorEnabled gates the CR→service ResourceProjector
	// (R3-2 P6). Default true (current behavior); AGENTTEAMS_KINE=off
	// disables it unconditionally — the projector is a CR read source
	// that must not run without an apiserver.
	ResourceProjectorEnabled bool
	// ServiceURL is the agentteams-service root used for observation
	// writeback. Empty disables the status pusher. When unified entry is
	// enabled it also selects the service as the /api backend (see the
	// unified-entry initializer), so it is NOT the ReMe replay source.
	ServiceURL string
	// ReMeServiceURL is the agentteams-service root used only by the
	// controller-side ReMe replay injection (doc 10 §5.3). Kept separate
	// from ServiceURL: setting ServiceURL switches the unified-entry /api
	// route to the service, which changes gateway routing for every API
	// route the service does not serve itself.
	ReMeServiceURL string
	// ReMeAutoProvision makes worker creation provision a platform ReMe
	// agent row for DSH workers that have none (doc 10 §5.3). Default
	// false: only agents explicitly declared "this agent uses central
	// ReMe" (an existing row) get wired.
	ReMeAutoProvision bool
	// ServiceManagerCutover routes the public Manager CRUD/read endpoints
	// through the agentteams-service API. The controller keeps its auth
	// middleware and other Manager operational endpoints. Off by default so
	// the existing CRD path and rollback remain available.
	ServiceManagerCutover bool
	// ServiceWorkerReadCutover routes GET/list Workers through the service
	// read API while Worker writes stay on the controller until Worker PUT is
	// native. Off by default.
	ServiceWorkerReadCutover bool
	// ServiceTeamReadCutover routes Team GET/list through the service read
	// API. Requires the service's read-through refresh to be off so reads do
	// not loop controller -> service -> controller.
	ServiceTeamReadCutover bool
	// ServiceHumanReadCutover routes Human GET/list through the service read
	// API. Requires the service's read-through refresh to be off so reads do
	// not loop controller -> service -> controller.
	ServiceHumanReadCutover bool
	// ServiceHumanWriteCutover routes Human POST/PUT/DELETE to the service
	// write API. Off keeps the legacy CRD write path.
	ServiceHumanWriteCutover bool
	// ServiceTeamWriteCutover routes Team POST/PUT/DELETE to the service write
	// API. Off keeps the legacy CRD write path.
	ServiceTeamWriteCutover bool
	// ServiceWorkerWriteCutover routes admin/manager Worker writes to the
	// service write API. Scoped Worker PUT stays on the controller.
	ServiceWorkerWriteCutover bool
	// ServiceModelAccessTableCutover routes ModelAccessTable CRUD/read to the
	// service API. R3-1 default: ON — the grant tables live in
	// res.model_access_tables and the controller's indirect grant resolution
	// reads them through the service too. Set
	// AGENTTEAMS_SERVICE_MODEL_ACCESS_TABLE_CUTOVER=false only for rollback
	// to the legacy ModelAccessTable CRD path.
	ServiceModelAccessTableCutover bool

	// UnifiedEntryEnabled turns on the single-entry front door: the
	// controller registers /api (data+execution plane) and /dashboard on the
	// Higress gateway so clients only need one AgentTeams address.
	UnifiedEntryEnabled bool
	// EntryInternalURL / EntryExternalURL are the single AgentTeams entry
	// (Higress) addresses shown to operators. Informational only; the routes
	// themselves are registered on the gateway.
	EntryInternalURL string
	EntryExternalURL string
	// DashboardURL is the dashboard upstream served behind /dashboard when the
	// unified entry is enabled. Empty skips the dashboard route.
	DashboardURL string

	// TaskForge gateway/tooling.
	TaskForgeURL          string
	TaskForgeClaimsSecret string
	// TaskForgeClaimsAudience scopes controller->service claims (v1).
	// Empty keeps the legacy v0 canonical.
	TaskForgeClaimsAudience string
	TaskForgeTimeout        time.Duration
	TaskForgeToken          string
	TaskForgeEnabled        bool
	// TaskForgeTaskListCutover replaces the legacy GET /api/v1/tasks
	// projection with the TaskForge list. Off by default.
	TaskForgeTaskListCutover bool
	// TaskForgeDualWrite gates the signal-outbox mirror into the task
	// module (the meta mirrors were removed in a later cutover). Off by default.
	TaskForgeDualWrite bool
	// TaskForgeRoutesCutover moves the legacy project/task business routes
	// (project lifecycle + task writes) to the task module. Off by default.
	TaskForgeRoutesCutover bool
	// TaskForgeReadCutover serves /projects/{id}/workflow from the task
	// module DB projection with meta fallback . Off by default.
	TaskForgeReadCutover bool
	// TaskForgeMetaCutover (detail) serves GET /projects/{id}/meta and
	// GET /tasks/{id}/meta from service rows. Service primary, legacy meta
	// object fallback only on a service 404 (denials and service faults fail
	// closed); X-Workflow-Source reports the source. Off by default.
	TaskForgeMetaCutover bool
	// TaskForgeRecoveryCutover switches the Worker recovery endpoints
	// (GET /api/v1/tasks/recoverable + POST /api/v1/tasks/{id}/execution) onto
	// the task/v1 state backend seam: task documents are read through the
	// backend (service rows when AGENTTEAMS_TASKFORGE_TASK_V1_BACKEND=r1) and
	// execution commits CAS against the backend version token instead of the
	// OSS meta.json directly. The discover face falls back to the classic
	// object scan when a backend listing fails. Off by default.
	TaskForgeRecoveryCutover bool
	// TaskForgeTaskV1Backend selects the task/v1 protocol state backend
	// (task/v1 design): "file" (OSS meta.json ETag/If-Match CAS, default) or
	// "r1" (taskforge client → service /internal/v1;). Validation and
	// startup fail-fast live in server.taskStateBackendFromName.
	TaskForgeTaskV1Backend string
	// TaskForgeDualWriteRequired makes the mirror a precondition of a
	// project meta write (write cutover).
	TaskForgeDualWriteRequired bool
	// TaskForgeStopMetaWrites freezes task meta commits (stop window,).
	TaskForgeStopMetaWrites bool
	// TaskDispatchRequireMatrixReady gates task handoff creation and Matrix
	// assignment delivery on the recipient Harness having reported
	// matrixSyncReady for its current runtime start (#1819 R1/R2 gate).
	// Off by default: legacy runtimes never report it.
	TaskDispatchRequireMatrixReady bool
	// AuditDenyEnabled installs the controller authorization-deny audit hook
	// (audit action "authz_deny"). Off by default: denials keep their existing
	// 403 response and no audit write happens unless explicitly enabled.
	AuditDenyEnabled bool

	// Provider selection (driven by Helm values)
	GatewayProvider string // "higress"     | "ai-gateway"
	StorageProvider string // "minio" | "oss" | "s3"

	// Higress (self-hosted gateway)
	HigressBaseURL       string
	HigressCookieFile    string
	HigressAdminUser     string
	HigressAdminPassword string

	// Worker backend selection
	WorkerBackend        string
	WorkerBackendRuntime string

	// Region (used by AI Gateway / OSS, etc.)
	Region string

	// AI Gateway (Alibaba Cloud APIG) — only used when GatewayProvider == "ai-gateway"
	GWEndpoint   string
	GWGatewayID  string
	GWModelAPIID string
	GWEnvID      string

	// Object storage bucket (shared by minio and oss backends)
	OSSBucket string

	WorkerDepsStorageBucket   string
	WorkerDepsStorageEndpoint string
	WorkerDepsMountAuthType   string
	WorkerDepsMountRoleName   string

	// Credential provider sidecar (agentteams-credential-provider) used by the
	// controller to obtain STS tokens for its own cloud SDK clients (APIG,
	// OSS) and for downstream worker credential issuance. Empty when the
	// sidecar is not deployed (e.g. self-hosted higress+minio stack).
	CredentialProviderURL string

	// Kubernetes Backend
	K8sNamespace    string
	K8sWorkerCPU    string
	K8sWorkerMemory string

	// Legacy sandbox backend knobs. The open-source controller does not
	// register the OpenKruise sandbox backend.
	SandboxProviderType          string
	SandboxCapabilities          string
	SandboxPrewarmSize           int
	SandboxPrewarmSizeConfigured bool

	// Manager deployment (Initializer creates the Manager CR if enabled)
	ManagerEnabled          bool
	ManagerModel            string
	ManagerRuntime          string
	ManagerImage            string
	ManagerSpecResources    *v1beta1.AgentResourceRequirements
	K8sManagerCPURequest    string
	K8sManagerMemoryRequest string
	K8sManagerCPU           string
	K8sManagerMemory        string

	// DefaultWorkerRuntime is applied by the Worker reconciler when a Worker
	// CR has spec.runtime unset, before falling back to "codex". Sourced
	// from AGENTTEAMS_DEFAULT_WORKER_RUNTIME at install time. Manager pods use
	// ManagerRuntime instead, since Backend.Create is shared between both
	// and only the caller knows which env var applies.
	DefaultWorkerRuntime string

	// Controller URL (advertised to workers for STS refresh etc.)
	ControllerURL string

	// ControllerName identifies this controller instance. When multiple
	// agentteams-controller deployments live in the same namespace (e.g. separate
	// Helm releases), each must use a distinct LeaderElection lease to avoid
	// one instance blocking the other. Sourced from AGENTTEAMS_CONTROLLER_NAME;
	// if empty, leader election falls back to the legacy global lease name.
	ControllerName string

	// Embedded-mode Manager Agent container mounts (host paths, read from env)
	ManagerWorkspaceDir string // e.g. ~/agentteams-manager — mounted as /root/manager-workspace
	HostShareDir        string // e.g. ~/ — mounted as /host-share
	ManagerConsolePort  string // host port for manager console (default: 18888)

	// Docker worker console host ports (embedded mode). The controller picks a
	// random host port in this inclusive range for each worker console binding
	// (AGENTTEAMS_CONSOLE_PORT). Defaults: 10000..20000. Sourced from
	// AGENTTEAMS_CONSOLE_HOST_PORT_MIN / AGENTTEAMS_CONSOLE_HOST_PORT_MAX.
	ConsoleHostPortMin int
	ConsoleHostPortMax int

	// Pre-generated Manager secrets (from install script env)
	ManagerPassword   string // Matrix password for manager user
	ManagerGatewayKey string // Gateway API key for manager consumer

	// Matrix server
	MatrixServerURL         string
	MatrixDomain            string
	MatrixRegistrationToken string
	MatrixAdminUser         string
	MatrixAdminPassword     string
	MatrixE2EE              bool

	// Matrix AppService mode
	MatrixAppServiceEnabled            bool
	MatrixAppServiceID                 string
	MatrixAppServiceASToken            string
	MatrixAppServiceHSToken            string
	MatrixAppServiceSenderLocalpart    string
	MatrixAppServiceUserNamespaceRegex string
	MatrixAppServicePushURL            string

	// Auto-generation tracking (not exported to env / child containers)
	MatrixAppServiceASTokenAutoGenerated bool `json:"-"`
	MatrixAppServiceHSTokenAutoGenerated bool `json:"-"`

	// Object storage (embedded MinIO)
	OSSStoragePrefix string

	// AI model
	DefaultModel       string
	EmbeddingModel     string
	Runtime            string
	ModelContextWindow int
	ModelMaxTokens     int
	ModelVision        *bool // nil = use model default; overrides model-level vision capability
	ModelReasoning     *bool // nil = use model default; overrides model-level reasoning capability

	VoiceNavigationModel string // empty uses DefaultModel

	// LLM provider (for Gateway initialization)
	LLMProvider                string
	LLMAPIKey                  string
	OpenAIBaseURL              string // AGENTTEAMS_OPENAI_BASE_URL — custom base URL for openai-compat providers
	AIStreamIdleTimeoutSeconds int    // AGENTTEAMS_AI_STREAM_IDLE_TIMEOUT_SECONDS

	// Element Web URL (for Gateway route initialization)
	ElementWebURL string

	// Locale used to render the first-boot Manager onboarding prompt
	// (welcome message). Sourced from the install-time AGENTTEAMS_LANGUAGE
	// (zh / en) and TZ env vars that the install script forwards into
	// the controller container. Both are advisory hints — the controller
	// only embeds them as plain text in the welcome prompt; the agent
	// itself decides how to interpret them when greeting the admin.
	UserLanguage string
	UserTimezone string

	// CMS observability
	CMSTracesEnabled  bool
	CMSMetricsEnabled bool
	CMSEndpoint       string
	CMSLicenseKey     string
	CMSProject        string
	CMSWorkspace      string
	CMSServiceName    string

	// Pre-resolved worker environment defaults (passed to worker containers)
	WorkerEnv WorkerEnvDefaults
}

// DefaultHarnessWorkspaceBaseDir is the default base for per-agent harness
// workspace roots inside worker containers; it matches the historical
// HOME=/root/agentteams-fs/agents/<name> layout.
const DefaultHarnessWorkspaceBaseDir = "/root/agentteams-fs/agents"

// WorkerEnvDefaults holds environment variable defaults injected into worker and manager containers.
// All values are resolved once at config load time from the controller's own environment.
type WorkerEnvDefaults struct {
	MatrixDomain         string
	FSEndpoint           string
	FSBucket             string
	StoragePrefix        string
	StorageProvider      string
	ControllerURL        string
	AIGatewayURL         string
	MatrixURL            string
	AdminUser            string
	Runtime              string // "docker" for embedded, "k8s" for incluster
	DefaultWorkerRuntime string
	YoloMode             bool // AGENTTEAMS_YOLO=1 — propagated to managers and workers
	MatrixDebug          bool // AGENTTEAMS_MATRIX_DEBUG=1 — propagated to managers and workers,
	// KernelTaskForge makes the TeamHarness plugin in managers/workers call the
	// controller gateway (service path) instead of shared/*/meta.json.
	KernelTaskForge bool // AGENTTEAMS_KERNEL_TASKFORGE=1
	// translated to OPENCLAW_MATRIX_DEBUG=1 by the container entrypoints to
	// enable structured INFO-level traces in the openclaw matrix plugin.

	// CMS observability (propagated to all workers and managers)
	CMSTracesEnabled  bool
	CMSMetricsEnabled bool
	CMSEndpoint       string
	CMSLicenseKey     string
	CMSProject        string
	CMSWorkspace      string

	// SkillsAPIURL is propagated to workers as SKILLS_API_URL.
	// Sourced from SKILLS_API_URL, falling back to AGENTTEAMS_SKILLS_API_URL.
	SkillsAPIURL string

	// NacosAuthType is propagated to workers as NACOS_AUTH_TYPE.
	// Sourced from NACOS_AUTH_TYPE.
	// Typical value: "sts-agentteams".
	NacosAuthType string

	// NPMRegistry is propagated to workers and managers as
	// NPM_CONFIG_REGISTRY. Sourced from AGENTTEAMS_NPM_REGISTRY.
	// Worker containers change HOME at runtime, so the image build-time
	// NPM_REGISTRY arg / /root/.npmrc does not apply to coding-CLI
	// installs; this deployment-level value is what routes runtime npm
	// traffic (controller exec installs and the worker bridge) to an
	// internal registry mirror or offline-capable registry.
	NPMRegistry string

	// HarnessWorkspaceBaseDir is the controller-side base for per-agent
	// harness roots. Injected per worker as AGENTTEAMS_HARNESS_WORKSPACE_DIR
	// = <base>/<workerName> (and HOME/AGENTTEAMS_WORKER_HOME when the base
	// is non-default), and read by the TeamHarness plugin so the runtime
	// workspace is pinned explicitly. Sourced from
	// AGENTTEAMS_HARNESS_WORKSPACE_BASE_DIR, falling back to
	// AGENTTEAMS_AGENT_FS_DIR, then /root/agentteams-fs/agents (the default
	// that matches the runtime HOME/WorkingDir layout).
	HarnessWorkspaceBaseDir string
}

type managerSpecEnv struct {
	Model     string                            `json:"model"`
	Runtime   string                            `json:"runtime"`
	Image     string                            `json:"image"`
	Resources v1beta1.AgentResourceRequirements `json:"resources"`
}

func LoadConfig() *Config {
	kubeMode := envOrDefault("AGENTTEAMS_KUBE_MODE", "embedded")
	metricsBindAddr := os.Getenv("AGENTTEAMS_METRICS_BIND_ADDR")
	if metricsBindAddr == "" {
		if kubeMode == "embedded" {
			metricsBindAddr = "0"
		} else {
			metricsBindAddr = ":8080"
		}
	}

	dataDir := envOrDefault("AGENTTEAMS_DATA_DIR", "/data/agentteams-controller")
	if !filepath.IsAbs(dataDir) {
		if wd, err := os.Getwd(); err == nil {
			dataDir = filepath.Join(wd, dataDir)
		}
	}

	resourceAutoPrefix := envBoolDefault("AGENTTEAMS_RESOURCE_AUTOPREFIX", true)
	resourcePrefix := ""
	if resourceAutoPrefix {
		resourcePrefix = envOrDefault("AGENTTEAMS_RESOURCE_PREFIX", "agentteams-")
	}
	// ContainerPrefix defaults to "${resourcePrefix}worker-" when auto-prefix
	// is enabled. AGENTTEAMS_PROXY_CONTAINER_PREFIX remains an explicit override.
	containerPrefix := os.Getenv("AGENTTEAMS_PROXY_CONTAINER_PREFIX")
	if containerPrefix == "" && resourceAutoPrefix {
		containerPrefix = resourcePrefix + "worker-"
	}

	// Object-storage settings share one authoritative bucket. The storage
	// prefix model is "<mc alias>/<bucket>" (see oss.Config.StoragePrefix),
	// so its default must track AGENTTEAMS_FS_BUCKET: the admin client
	// (EnsureBucket/EnsureUser), the mc CLI paths and the minio-go
	// conditional writes must all address the same bucket. An explicit
	// AGENTTEAMS_STORAGE_PREFIX still wins over the derivation.
	storageBucket := envOrDefault("AGENTTEAMS_FS_BUCKET", "agentteams-storage")
	defaultStoragePrefix := "agentteams/" + storageBucket

	consoleHostPortMin, consoleHostPortMax, rangeErr := consoleHostPortRange()
	if rangeErr != nil {
		panic(fmt.Sprintf("invalid worker console host port range: %v", rangeErr))
	}

	taskForgeURL := strings.TrimRight(strings.TrimSpace(os.Getenv("AGENTTEAMS_TASKFORGE_URL")), "/")
	taskForgeSecret := os.Getenv("AGENTTEAMS_TASKFORGE_CLAIMS_SECRET")
	taskForgeAudience := "agentteams-service"
	if v, ok := os.LookupEnv("AGENTTEAMS_TASKFORGE_CLAIMS_AUDIENCE"); ok {
		taskForgeAudience = strings.TrimSpace(v)
	}
	taskForgeTimeout := 10 * time.Second
	if taskForgeURL != "" {
		u, err := url.Parse(taskForgeURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			panic("AGENTTEAMS_TASKFORGE_URL must be an absolute http(s) URL")
		}
		if taskForgeSecret != "" && len(taskForgeSecret) < 16 {
			panic("AGENTTEAMS_TASKFORGE_CLAIMS_SECRET must be at least 16 bytes when set")
		}
		if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_TASKFORGE_TIMEOUT")); raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil || d <= 0 {
				panic("AGENTTEAMS_TASKFORGE_TIMEOUT must be a positive duration")
			}
			taskForgeTimeout = d
		}
	}

	cfg := &Config{
		KubeMode:        kubeMode,
		KineEnabled:     parseKineEnabled(os.Getenv("AGENTTEAMS_KINE")),
		DataDir:         dataDir,
		HTTPAddr:        envOrDefault("AGENTTEAMS_HTTP_ADDR", ":8090"),
		MetricsBindAddr: metricsBindAddr,
		ConfigDir:       envOrDefault("AGENTTEAMS_CONFIG_DIR", "/root/agentteams-fs/agentteams-config"),
		CRDDir:          envOrDefault("AGENTTEAMS_CRD_DIR", "/opt/agentteams/config/crd"),
		SkillsDir:       envOrDefault("AGENTTEAMS_SKILLS_DIR", "/opt/agentteams/agent/skills"),

		ResourcePrefix:     resourcePrefix,
		ResourceAutoPrefix: resourceAutoPrefix,

		SocketPath:         envOrDefault("AGENTTEAMS_PROXY_SOCKET", "/var/run/docker.sock"),
		ContainerPrefix:    containerPrefix,
		ConsoleHostPortMin: consoleHostPortMin,
		ConsoleHostPortMax: consoleHostPortMax,

		AuthAudience: firstNonEmpty(
			os.Getenv("AGENTTEAMS_AUTH_AUDIENCE"),
			envOrDefault("AGENTTEAMS_AUTH_AUDIENCE", "agentteams-controller"),
		),
		AuthTokenExpirationSeconds: int64(envOrDefaultInt("AGENTTEAMS_AUTH_TOKEN_EXPIRATION_SECONDS", int(backend.DefaultAuthTokenExpirationSeconds))),
		PromptOriginPublicKey:      os.Getenv("AGENTTEAMS_PROMPT_ORIGIN_PUBLIC_KEY"),

		InternalToken:        os.Getenv("AGENTTEAMS_INTERNAL_TOKEN"),
		ExternalAgentBackend: strings.ToLower(strings.TrimSpace(os.Getenv("AGENTTEAMS_EXTERNAL_AGENT_BACKEND"))),
		AuthBackend:          parseAuthBackend(os.Getenv("AGENTTEAMS_AUTH_BACKEND")),
		ServiceURL:           os.Getenv("AGENTTEAMS_SERVICE_URL"),
		ReMeServiceURL:       os.Getenv("AGENTTEAMS_CONTROLLER_REME_SERVICE_URL"),

		// With AGENTTEAMS_KINE=off the reconcile driver is the only
		// reconcile event source (R3-2 P4/P7); default it on in that
		// mode unless explicitly set.
		ReconcileDriverEnabled: envBoolDefault("AGENTTEAMS_RECONCILE_DRIVER_ENABLED", kineOffDefault()),
		ReconcilePollInterval:  parseReconcilePollInterval(os.Getenv("AGENTTEAMS_RECONCILE_POLL_INTERVAL")),
		ResourceProjectorEnabled: envBoolDefault("AGENTTEAMS_RESOURCE_PROJECTOR_ENABLED", true),

		ReMeAutoProvision:              envBoolDefault("AGENTTEAMS_CONTROLLER_REME_AUTO_PROVISION", false),
		ServiceManagerCutover:          envBoolDefault("AGENTTEAMS_SERVICE_MANAGER_CUTOVER", false),
		ServiceWorkerReadCutover:       envBoolDefault("AGENTTEAMS_SERVICE_WORKER_READ_CUTOVER", false),
		ServiceTeamReadCutover:         envBoolDefault("AGENTTEAMS_SERVICE_TEAM_READ_CUTOVER", false),
		ServiceHumanReadCutover:        envBoolDefault("AGENTTEAMS_SERVICE_HUMAN_READ_CUTOVER", false),
		ServiceHumanWriteCutover:       envBoolDefault("AGENTTEAMS_SERVICE_HUMAN_WRITE_CUTOVER", false),
		ServiceTeamWriteCutover:        envBoolDefault("AGENTTEAMS_SERVICE_TEAM_WRITE_CUTOVER", false),
		ServiceWorkerWriteCutover:      envBoolDefault("AGENTTEAMS_SERVICE_WORKER_WRITE_CUTOVER", false),
		ServiceModelAccessTableCutover: envBoolDefault("AGENTTEAMS_SERVICE_MODEL_ACCESS_TABLE_CUTOVER", true),

		UnifiedEntryEnabled: envBool("AGENTTEAMS_UNIFIED_ENTRY_ENABLED"),
		EntryInternalURL:    os.Getenv("AGENTTEAMS_ENTRY_INTERNAL_URL"),
		EntryExternalURL:    os.Getenv("AGENTTEAMS_ENTRY_EXTERNAL_URL"),
		DashboardURL:        os.Getenv("AGENTTEAMS_DASHBOARD_URL"),

		TaskForgeURL:                   taskForgeURL,
		TaskForgeClaimsSecret:          taskForgeSecret,
		TaskForgeClaimsAudience:        taskForgeAudience,
		TaskForgeTimeout:               taskForgeTimeout,
		TaskForgeToken:                 os.Getenv("AGENTTEAMS_TASKFORGE_INTERNAL_TOKEN"),
		TaskForgeEnabled:               taskForgeURL != "",
		TaskForgeTaskListCutover:       envBoolDefault("AGENTTEAMS_TASKFORGE_TASK_LIST_CUTOVER", false),
		TaskForgeDualWrite:             envBoolDefault("AGENTTEAMS_TASKFORGE_DUAL_WRITE", false),
		TaskForgeRoutesCutover:         envBoolDefault("AGENTTEAMS_TASKFORGE_ROUTES_CUTOVER", false),
		TaskForgeReadCutover:           envBoolDefault("AGENTTEAMS_TASKFORGE_READ_CUTOVER", false),
		TaskForgeMetaCutover:           envBoolDefault("AGENTTEAMS_TASKFORGE_META_CUTOVER", false),
		TaskForgeTaskV1Backend:         envOrDefault("AGENTTEAMS_TASKFORGE_TASK_V1_BACKEND", "file"),
		TaskForgeDualWriteRequired:     envBoolDefault("AGENTTEAMS_TASKFORGE_DUAL_WRITE_REQUIRED", false),
		TaskForgeStopMetaWrites:        envBoolDefault("AGENTTEAMS_TASKFORGE_STOP_META_WRITES", false),
		TaskDispatchRequireMatrixReady: envBoolDefault("AGENTTEAMS_TASK_DISPATCH_REQUIRE_MATRIX_READY", false),
		AuditDenyEnabled:               envBoolDefault("AGENTTEAMS_AUDIT_DENY_ENABLED", false),
		TaskForgeRecoveryCutover:       envBoolDefault("AGENTTEAMS_TASKFORGE_RECOVERY_CUTOVER", false),

		GatewayProvider: envOrDefault("AGENTTEAMS_GATEWAY_PROVIDER", "higress"),
		StorageProvider: envOrDefault("AGENTTEAMS_STORAGE_PROVIDER", "minio"),

		CredentialProviderURL: os.Getenv("AGENTTEAMS_CREDENTIAL_PROVIDER_URL"),

		HigressBaseURL:    envOrDefault("AGENTTEAMS_AI_GATEWAY_ADMIN_URL", "http://127.0.0.1:8001"),
		HigressCookieFile: os.Getenv("HIGRESS_COOKIE_FILE"),
		// Higress and Matrix share the same admin credentials.
		HigressAdminUser:     os.Getenv("AGENTTEAMS_ADMIN_USER"),
		HigressAdminPassword: os.Getenv("AGENTTEAMS_ADMIN_PASSWORD"),

		WorkerBackend: firstNonEmpty(
			os.Getenv("AGENTTEAMS_WORKER_BACKEND"),
			os.Getenv("AGENTTEAMS_ALIYUN_WORKER_BACKEND"),
		),
		WorkerBackendRuntime: os.Getenv("AGENTTEAMS_WORKER_BACKEND_RUNTIME"),

		Region: envOrDefault("AGENTTEAMS_REGION", "cn-hangzhou"),

		GWEndpoint:   os.Getenv("AGENTTEAMS_APIG_ENDPOINT"),
		GWGatewayID:  os.Getenv("AGENTTEAMS_GW_GATEWAY_ID"),
		GWModelAPIID: os.Getenv("AGENTTEAMS_GW_MODEL_API_ID"),
		GWEnvID:      os.Getenv("AGENTTEAMS_GW_ENV_ID"),

		OSSBucket: storageBucket,
		WorkerDepsStorageBucket: firstNonEmpty(
			os.Getenv("AGENTTEAMS_WORKER_DEPS_STORAGE_BUCKET"),
			os.Getenv("AGENTTEAMS_FS_BUCKET"),
			os.Getenv("AGENTTEAMS_FS_BUCKET"),
			"agentteams-storage",
		),
		WorkerDepsStorageEndpoint: firstNonEmpty(
			os.Getenv("AGENTTEAMS_WORKER_DEPS_STORAGE_ENDPOINT"),
			os.Getenv("AGENTTEAMS_FS_ENDPOINT"),
			os.Getenv("AGENTTEAMS_FS_ENDPOINT"),
		),
		WorkerDepsMountAuthType: envOrDefault("AGENTTEAMS_MOUNT_AUTH_TYPE", "RRSA"),
		WorkerDepsMountRoleName: os.Getenv("AGENTTEAMS_MOUNT_ROLE_NAME"),

		K8sNamespace:    os.Getenv("AGENTTEAMS_K8S_NAMESPACE"),
		K8sWorkerCPU:    envOrDefault("AGENTTEAMS_K8S_WORKER_CPU", "1000m"),
		K8sWorkerMemory: envOrDefault("AGENTTEAMS_K8S_WORKER_MEMORY", "2Gi"),

		SandboxProviderType:          envOrDefault("AGENTTEAMS_SANDBOX_PROVIDER_TYPE", "openkruise"),
		SandboxCapabilities:          os.Getenv("AGENTTEAMS_SANDBOX_CAPABILITIES"),
		SandboxPrewarmSize:           envOrDefaultInt("AGENTTEAMS_SANDBOX_PREWARM_SIZE", backend.DefaultSandboxPrewarmSize),
		SandboxPrewarmSizeConfigured: os.Getenv("AGENTTEAMS_SANDBOX_PREWARM_SIZE") != "",

		ManagerEnabled:          envOrDefault("AGENTTEAMS_MANAGER_ENABLED", "true") == "true",
		ManagerModel:            firstNonEmpty(os.Getenv("AGENTTEAMS_MANAGER_MODEL"), envOrDefault("AGENTTEAMS_DEFAULT_MODEL", "qwen3.8-flash")),
		ManagerRuntime:          envOrDefault("AGENTTEAMS_MANAGER_RUNTIME", "qwenpaw"),
		ManagerImage:            os.Getenv("AGENTTEAMS_MANAGER_IMAGE"),
		DefaultWorkerRuntime:    envOrDefault("AGENTTEAMS_DEFAULT_WORKER_RUNTIME", "codex"),
		K8sManagerCPURequest:    envOrDefault("AGENTTEAMS_K8S_MANAGER_CPU_REQUEST", "500m"),
		K8sManagerMemoryRequest: envOrDefault("AGENTTEAMS_K8S_MANAGER_MEMORY_REQUEST", "1Gi"),
		K8sManagerCPU:           envOrDefault("AGENTTEAMS_K8S_MANAGER_CPU", "2"),
		K8sManagerMemory:        envOrDefault("AGENTTEAMS_K8S_MANAGER_MEMORY", "4Gi"),

		ControllerURL:  os.Getenv("AGENTTEAMS_CONTROLLER_URL"),
		ControllerName: os.Getenv("AGENTTEAMS_CONTROLLER_NAME"),

		ManagerWorkspaceDir: os.Getenv("AGENTTEAMS_WORKSPACE_DIR"),
		HostShareDir:        os.Getenv("AGENTTEAMS_HOST_SHARE_DIR"),
		ManagerConsolePort:  envOrDefault("AGENTTEAMS_PORT_MANAGER_CONSOLE", "18888"),
		ManagerPassword:     os.Getenv("AGENTTEAMS_MANAGER_PASSWORD"),
		ManagerGatewayKey:   os.Getenv("AGENTTEAMS_MANAGER_GATEWAY_KEY"),

		MatrixServerURL:         envOrDefault("AGENTTEAMS_MATRIX_URL", "http://matrix-local.agentteams.io:8080"),
		MatrixDomain:            envOrDefault("AGENTTEAMS_MATRIX_DOMAIN", "matrix-local.agentteams.io:8080"),
		MatrixRegistrationToken: envOrDefault("AGENTTEAMS_MATRIX_REGISTRATION_TOKEN", os.Getenv("AGENTTEAMS_REGISTRATION_TOKEN")),
		MatrixAdminUser:         os.Getenv("AGENTTEAMS_ADMIN_USER"),
		MatrixAdminPassword:     os.Getenv("AGENTTEAMS_ADMIN_PASSWORD"),
		MatrixE2EE:              os.Getenv("AGENTTEAMS_MATRIX_E2EE") == "1" || os.Getenv("AGENTTEAMS_MATRIX_E2EE") == "true",

		MatrixAppServiceEnabled:            os.Getenv("AGENTTEAMS_MATRIX_APPSERVICE_ENABLED") != "0" && os.Getenv("AGENTTEAMS_MATRIX_APPSERVICE_ENABLED") != "false",
		MatrixAppServiceID:                 envOrDefault("AGENTTEAMS_MATRIX_APPSERVICE_ID", "agentteams-controller"),
		MatrixAppServiceASToken:            os.Getenv("AGENTTEAMS_MATRIX_APPSERVICE_AS_TOKEN"),
		MatrixAppServiceHSToken:            os.Getenv("AGENTTEAMS_MATRIX_APPSERVICE_HS_TOKEN"),
		MatrixAppServiceSenderLocalpart:    envOrDefault("AGENTTEAMS_MATRIX_APPSERVICE_SENDER_LOCALPART", "agentteams-controller"),
		MatrixAppServiceUserNamespaceRegex: os.Getenv("AGENTTEAMS_MATRIX_APPSERVICE_USER_NAMESPACE_REGEX"),

		OSSStoragePrefix: envOrDefault("AGENTTEAMS_STORAGE_PREFIX", defaultStoragePrefix),

		DefaultModel:       envOrDefault("AGENTTEAMS_DEFAULT_MODEL", "qwen3.8-flash"),
		EmbeddingModel:     os.Getenv("AGENTTEAMS_EMBEDDING_MODEL"),
		Runtime:            envOrDefault("AGENTTEAMS_RUNTIME", "docker"),
		ModelContextWindow: envOrDefaultInt("AGENTTEAMS_MODEL_CONTEXT_WINDOW", 0),
		ModelMaxTokens:     envOrDefaultInt("AGENTTEAMS_MODEL_MAX_TOKENS", 0),
		ModelVision:        envOptionalBool("AGENTTEAMS_MODEL_VISION"),
		ModelReasoning:     envOptionalBool("AGENTTEAMS_MODEL_REASONING"),

		VoiceNavigationModel: os.Getenv("AGENTTEAMS_VOICE_NAVIGATION_MODEL"),

		LLMProvider:                envOrDefault("AGENTTEAMS_LLM_PROVIDER", "qwen"),
		LLMAPIKey:                  os.Getenv("AGENTTEAMS_LLM_API_KEY"),
		OpenAIBaseURL:              os.Getenv("AGENTTEAMS_OPENAI_BASE_URL"),
		AIStreamIdleTimeoutSeconds: envOrDefaultInt("AGENTTEAMS_AI_STREAM_IDLE_TIMEOUT_SECONDS", 900),
		ElementWebURL:              os.Getenv("AGENTTEAMS_ELEMENT_WEB_URL"),

		UserLanguage: envOrDefault("AGENTTEAMS_LANGUAGE", "zh"),
		UserTimezone: envOrDefault("TZ", "Asia/Shanghai"),

		CMSTracesEnabled:  envBool("AGENTTEAMS_CMS_TRACES_ENABLED"),
		CMSMetricsEnabled: envBool("AGENTTEAMS_CMS_METRICS_ENABLED"),
		CMSEndpoint:       os.Getenv("AGENTTEAMS_CMS_ENDPOINT"),
		CMSLicenseKey:     os.Getenv("AGENTTEAMS_CMS_LICENSE_KEY"),
		CMSProject:        os.Getenv("AGENTTEAMS_CMS_PROJECT"),
		CMSWorkspace:      os.Getenv("AGENTTEAMS_CMS_WORKSPACE"),
		CMSServiceName:    envOrDefault("AGENTTEAMS_CMS_SERVICE_NAME", "agentteams-manager"),

		WorkerEnv: WorkerEnvDefaults{
			MatrixDomain:         envOrDefault("AGENTTEAMS_MATRIX_DOMAIN", "matrix-local.agentteams.io:8080"),
			FSEndpoint:           os.Getenv("AGENTTEAMS_FS_ENDPOINT"),
			FSBucket:             storageBucket,
			StoragePrefix:        envOrDefault("AGENTTEAMS_STORAGE_PREFIX", defaultStoragePrefix),
			StorageProvider:      envOrDefault("AGENTTEAMS_STORAGE_PROVIDER", "minio"),
			ControllerURL:        os.Getenv("AGENTTEAMS_CONTROLLER_URL"),
			AIGatewayURL:         envOrDefault("AGENTTEAMS_AI_GATEWAY_URL", "http://aigw-local.agentteams.io:8080"),
			MatrixURL:            envOrDefault("AGENTTEAMS_MATRIX_URL", "http://matrix-local.agentteams.io:8080"),
			AdminUser:            os.Getenv("AGENTTEAMS_ADMIN_USER"),
			DefaultWorkerRuntime: envOrDefault("AGENTTEAMS_DEFAULT_WORKER_RUNTIME", "codex"),
			YoloMode:             envBool("AGENTTEAMS_YOLO"),
			MatrixDebug:          envBool("AGENTTEAMS_MATRIX_DEBUG"),
			KernelTaskForge:      envBool("AGENTTEAMS_KERNEL_TASKFORGE"),

			// CMS observability (propagated from controller env to all workers/managers)
			CMSTracesEnabled:  envBool("AGENTTEAMS_CMS_TRACES_ENABLED"),
			CMSMetricsEnabled: envBool("AGENTTEAMS_CMS_METRICS_ENABLED"),
			CMSEndpoint:       os.Getenv("AGENTTEAMS_CMS_ENDPOINT"),
			CMSLicenseKey:     os.Getenv("AGENTTEAMS_CMS_LICENSE_KEY"),
			CMSProject:        os.Getenv("AGENTTEAMS_CMS_PROJECT"),
			CMSWorkspace:      os.Getenv("AGENTTEAMS_CMS_WORKSPACE"),
			SkillsAPIURL:      envOrDefault("SKILLS_API_URL", os.Getenv("AGENTTEAMS_SKILLS_API_URL")),
			NacosAuthType:     os.Getenv("NACOS_AUTH_TYPE"),
			NPMRegistry:       strings.TrimSpace(os.Getenv("AGENTTEAMS_NPM_REGISTRY")),
			HarnessWorkspaceBaseDir: firstNonEmpty(
				strings.TrimSpace(os.Getenv("AGENTTEAMS_HARNESS_WORKSPACE_BASE_DIR")),
				strings.TrimSpace(os.Getenv("AGENTTEAMS_AGENT_FS_DIR")),
				DefaultHarnessWorkspaceBaseDir,
			),
		},
	}

	// In embedded mode, services (Tuwunel, MinIO) run inside the controller container.
	// The controller itself uses 127.0.0.1, but child containers (Manager, Workers) must
	// reach Matrix and MinIO via the controller's Docker network hostname. Keep the
	// configured AI Gateway URL worker-facing: the embedded installer provisions the
	// aigw-local.agentteams.io network alias, and the gateway route may be exposed
	// through a different hostname from the controller container.
	if cfg.KubeMode == "embedded" {
		if ctrlHost := extractHost(cfg.WorkerEnv.ControllerURL); ctrlHost != "" {
			cfg.WorkerEnv.MatrixURL = replaceHost(cfg.WorkerEnv.MatrixURL, ctrlHost)
			// The controller-host rewrite is only valid for the embedded
			// MinIO sidecar. External S3/OSS endpoints (e.g. RustFS) must
			// stay reachable as configured; rewriting them sends workers
			// back to the embedded MinIO and creates a storage split-brain.
			if cfg.usesMinIOStorage() {
				cfg.WorkerEnv.FSEndpoint = replaceHost(cfg.WorkerEnv.FSEndpoint, ctrlHost)
			}
		}
	}
	if cfg.usesMinIOStorage() {
		cfg.WorkerEnv.FSEndpoint = normalizeMinIOS3Endpoint(cfg.WorkerEnv.FSEndpoint)
	}

	if specJSON := os.Getenv("AGENTTEAMS_MANAGER_SPEC"); specJSON != "" {
		if err := applyManagerSpec(cfg, specJSON); err != nil {
			panic(fmt.Sprintf("invalid AGENTTEAMS_MANAGER_SPEC: %v", err))
		}
	}

	// Native sign-in chooses the model. Keep the gateway default for other runtimes.
	if cfg.ManagerRuntime == backend.RuntimeAntigravity {
		cfg.ManagerModel = ""
	}

	// Validate AppService tokens when AS mode is enabled.
	// Tokens must be provided via env vars (set by install script or manually).
	// We do NOT auto-generate at runtime to prevent token drift across restarts.
	if cfg.MatrixAppServiceEnabled {
		matrixControllerURL := firstNonEmpty(os.Getenv("AGENTTEAMS_MATRIX_APPSERVICE_CONTROLLER_URL"), cfg.ControllerURL)
		cfg.MatrixAppServicePushURL = appServicePushURL(matrixControllerURL)
		if cfg.MatrixAppServiceASToken == "" {
			panic("AGENTTEAMS_MATRIX_APPSERVICE_AS_TOKEN is required when AppService mode is enabled; run install script or set env var")
		}
		if cfg.MatrixAppServiceHSToken == "" {
			panic("AGENTTEAMS_MATRIX_APPSERVICE_HS_TOKEN is required when AppService mode is enabled; run install script or set env var")
		}
	}

	return cfg
}

// Namespace returns the effective K8s namespace, defaulting to "default".
func (c *Config) Namespace() string {
	if c.K8sNamespace != "" {
		return c.K8sNamespace
	}
	return "default"
}

// HasMinIOAdmin reports whether the local MinIO admin API is available.
func (c *Config) HasMinIOAdmin() bool {
	return c.WorkerEnv.FSEndpoint != ""
}

// CredsDir returns the directory for persisted worker credentials (embedded mode).
func (c *Config) CredsDir() string {
	return envOrDefault("AGENTTEAMS_CREDS_DIR", "/data/worker-creds")
}

// AgentFSDir returns the local filesystem root for agent workspaces.
func (c *Config) AgentFSDir() string {
	return envOrDefault("AGENTTEAMS_AGENT_FS_DIR", "/root/agentteams-fs/agents")
}

// WorkerAgentDir returns the source directory for builtin worker agent files.
func (c *Config) WorkerAgentDir() string {
	return envOrDefault("AGENTTEAMS_WORKER_AGENT_DIR", "/opt/agentteams/agent/worker-agent")
}

// PluginDir returns the directory of bundled plugin packages (each
// plugin.yaml + its skills/ tree). The skill catalog's plugin source
// reads it read-only; an absent dir simply means no plugin entries.
func (c *Config) PluginDir() string {
	return envOrDefault("AGENTTEAMS_PLUGIN_DIR", "/opt/agentteams/plugins")
}

// ManagerConfigPath returns the path to the Manager Agent's openclaw.json (embedded mode).
func (c *Config) ManagerConfigPath() string {
	return envOrDefault("AGENTTEAMS_MANAGER_CONFIG_PATH", "/root/openclaw.json")
}

// ManagerResources returns the resource requirements for the Manager Pod.
func (c *Config) ManagerResources() *backend.ResourceRequirements {
	return &backend.ResourceRequirements{
		CPURequest:    c.K8sManagerCPURequest,
		CPULimit:      c.K8sManagerCPU,
		MemoryRequest: c.K8sManagerMemoryRequest,
		MemoryLimit:   c.K8sManagerMemory,
	}
}

// Keep this format in sync with the tags accepted by the release workflow.
var releaseImageTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

func (c *Config) codexWorkerImage() string {
	tag := "v1.2.9"
	if releaseImageTag.MatchString(c.Version) {
		tag = c.Version
	}
	return envOrDefault("AGENTTEAMS_CODEX_WORKER_IMAGE", "higress-registry.cn-hangzhou.cr.aliyuncs.com/agentteams/agentteams-harness-codex:"+tag)
}

func (c *Config) DockerConfig() backend.DockerConfig {
	return backend.DockerConfig{
		QwenChatGPTImage:           os.Getenv("AGENTTEAMS_QWENPAW_CHATGPT_IMAGE"),
		DSHChatGPTImage:            os.Getenv("AGENTTEAMS_DEEPSEEK_CHATGPT_IMAGE"),
		WorkspacePromptDev:         c.KubeMode == "embedded" && envBool("AGENTTEAMS_LOCAL_PROMPT_MIGRATION_TEST"),
		PromptOriginPrivateKey:     c.PromptOriginPrivateKey,
		BubblewrapAppArmorReady:    envBool("AGENTTEAMS_BWRAP_APPARMOR_READY"),
		SocketPath:                 c.SocketPath,
		WorkerImage:                envOrDefault("AGENTTEAMS_WORKER_IMAGE", "higress-registry.cn-hangzhou.cr.aliyuncs.com/agentteams/agentteams-harness-openclaw:v1.2.8"),
		CopawWorkerImage:           envOrDefault("AGENTTEAMS_COPAW_WORKER_IMAGE", "agentteams/agentteams-copaw-worker:latest"),
		HermesWorkerImage:          envOrDefault("AGENTTEAMS_HERMES_WORKER_IMAGE", "agentteams/agentteams-harness-hermes:latest"),
		OpenHumanWorkerImage:       envOrDefault("AGENTTEAMS_OPENHUMAN_WORKER_IMAGE", "agentteams/agentteams-harness-openhuman:latest"),
		QwenPawWorkerImage:         envOrDefault("AGENTTEAMS_QWENPAW_WORKER_IMAGE", "agentteams/agentteams-harness-qwenpaw:latest"),
		DeepSeekHarnessWorkerImage: envOrDefault("AGENTTEAMS_DEEPSEEK_HARNESS_WORKER_IMAGE", "agentteams/agentteams-harness-deepseek:v0.1.2"),
		CodexWorkerImage:           c.codexWorkerImage(),
		AntigravityImage:           os.Getenv("AGENTTEAMS_ANTIGRAVITY_IMAGE"),
		PIWorkerImage:              envOrDefault("AGENTTEAMS_PI_WORKER_IMAGE", "agentteams/agentteams-harness-pi:latest"),
		OpenCodeWorkerImage:        envOrDefault("AGENTTEAMS_OPENCODE_WORKER_IMAGE", ""),
		ClaudeCodeWorkerImage:      os.Getenv("AGENTTEAMS_CLAUDECODE_WORKER_IMAGE"),
		DefaultNetwork:             envOrDefault("AGENTTEAMS_DOCKER_NETWORK", "agentteams-net"),
		ConsoleHostPortMin:         c.ConsoleHostPortMin,
		ConsoleHostPortMax:         c.ConsoleHostPortMax,
	}
}

func (c *Config) STSConfig() credentials.STSConfig {
	return credentials.STSConfig{
		OSSBucket:   c.OSSBucket,
		OSSEndpoint: firstNonEmpty(os.Getenv("AGENTTEAMS_FS_ENDPOINT"), c.WorkerEnv.FSEndpoint),
	}
}

// AIGatewayConfig returns the gateway.AIGatewayConfig used when
// GatewayProvider == "ai-gateway".
func (c *Config) AIGatewayConfig() gateway.AIGatewayConfig {
	return gateway.AIGatewayConfig{
		Region:     c.Region,
		Endpoint:   c.GWEndpoint,
		GatewayID:  c.GWGatewayID,
		ModelAPIID: c.GWModelAPIID,
		EnvID:      c.GWEnvID,
	}
}

// UsesAIGateway reports whether the controller should wire the AI Gateway
// (APIG) implementation of gateway.Client.
func (c *Config) UsesAIGateway() bool {
	return c.GatewayProvider == "ai-gateway"
}

// UsesExternalOSS reports whether the controller should talk to Alibaba
// Cloud OSS (existing bucket) instead of an embedded MinIO.
func (c *Config) UsesExternalOSS() bool {
	return c.StorageProvider == "oss"
}

// UsesExternalS3 reports whether the controller should talk to an
// external S3-compatible backend (e.g. RustFS) with fixed credentials.
// Unlike external OSS, the backend exposes the MinIO-compatible admin
// API, so per-worker users/policies are still ensured by the controller
// via mc (see MinIOAdminClient) — verified against RustFS 1.0.3.
func (c *Config) UsesExternalS3() bool {
	return c.StorageProvider == "s3"
}

func (c *Config) usesMinIOStorage() bool {
	provider := strings.ToLower(strings.TrimSpace(c.StorageProvider))
	return provider == "" || provider == "minio"
}

func (c *Config) K8sConfig() backend.K8sConfig {
	return backend.K8sConfig{
		Namespace:                  c.K8sNamespace,
		WorkerImage:                envOrDefault("AGENTTEAMS_WORKER_IMAGE", "higress-registry.cn-hangzhou.cr.aliyuncs.com/agentteams/agentteams-harness-openclaw:v1.2.8"),
		CopawWorkerImage:           envOrDefault("AGENTTEAMS_COPAW_WORKER_IMAGE", "agentteams/agentteams-copaw-worker:latest"),
		HermesWorkerImage:          envOrDefault("AGENTTEAMS_HERMES_WORKER_IMAGE", "agentteams/agentteams-harness-hermes:latest"),
		OpenHumanWorkerImage:       envOrDefault("AGENTTEAMS_OPENHUMAN_WORKER_IMAGE", "agentteams/agentteams-harness-openhuman:latest"),
		QwenPawWorkerImage:         envOrDefault("AGENTTEAMS_QWENPAW_WORKER_IMAGE", "agentteams/agentteams-harness-qwenpaw:latest"),
		DeepSeekHarnessWorkerImage: envOrDefault("AGENTTEAMS_DEEPSEEK_HARNESS_WORKER_IMAGE", "agentteams/agentteams-harness-deepseek:v0.1.2"),
		CodexWorkerImage:           c.codexWorkerImage(),
		PIWorkerImage:              envOrDefault("AGENTTEAMS_PI_WORKER_IMAGE", "agentteams/agentteams-harness-pi:latest"),
		OpenCodeWorkerImage:        envOrDefault("AGENTTEAMS_OPENCODE_WORKER_IMAGE", ""),
		ClaudeCodeWorkerImage:      os.Getenv("AGENTTEAMS_CLAUDECODE_WORKER_IMAGE"),
		WorkerCPU:                  c.K8sWorkerCPU,
		WorkerMemory:               c.K8sWorkerMemory,
		ControllerName:             c.ControllerName,
		ResourcePrefix:             c.ResourcePrefix,
	}
}

func (c *Config) SandboxConfig() backend.SandboxConfig {
	return backend.SandboxConfig{
		Namespace:                    c.K8sNamespace,
		ProviderType:                 c.SandboxProviderType,
		AgentRuntimeImage:            os.Getenv("AGENTTEAMS_SANDBOX_AGENT_RUNTIME_IMAGE"),
		WorkerImage:                  envOrDefault("AGENTTEAMS_WORKER_IMAGE", "higress-registry.cn-hangzhou.cr.aliyuncs.com/agentteams/agentteams-harness-openclaw:v1.2.8"),
		CopawWorkerImage:             envOrDefault("AGENTTEAMS_COPAW_WORKER_IMAGE", "agentteams/agentteams-copaw-worker:latest"),
		HermesWorkerImage:            envOrDefault("AGENTTEAMS_HERMES_WORKER_IMAGE", "agentteams/agentteams-harness-hermes:latest"),
		OpenHumanWorkerImage:         envOrDefault("AGENTTEAMS_OPENHUMAN_WORKER_IMAGE", "agentteams/agentteams-harness-openhuman:latest"),
		QwenPawWorkerImage:           envOrDefault("AGENTTEAMS_QWENPAW_WORKER_IMAGE", "agentteams/agentteams-harness-qwenpaw:latest"),
		DeepSeekHarnessWorkerImage:   envOrDefault("AGENTTEAMS_DEEPSEEK_HARNESS_WORKER_IMAGE", "agentteams/agentteams-harness-deepseek:v0.1.2"),
		CodexWorkerImage:             c.codexWorkerImage(),
		PIWorkerImage:                envOrDefault("AGENTTEAMS_PI_WORKER_IMAGE", "agentteams/agentteams-harness-pi:latest"),
		OpenCodeWorkerImage:          envOrDefault("AGENTTEAMS_OPENCODE_WORKER_IMAGE", ""),
		ClaudeCodeWorkerImage:        os.Getenv("AGENTTEAMS_CLAUDECODE_WORKER_IMAGE"),
		WorkerCPU:                    c.K8sWorkerCPU,
		WorkerMemory:                 c.K8sWorkerMemory,
		SandboxPrewarmSize:           c.SandboxPrewarmSize,
		SandboxPrewarmSizeConfigured: c.SandboxPrewarmSizeConfigured,
		ControllerName:               c.ControllerName,
		ResourcePrefix:               c.ResourcePrefix,
	}
}

func envOrDefault(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}

// generateRandomHex returns a cryptographically random hex string of n bytes (2n hex chars).
func generateRandomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	return hex.EncodeToString(b)
}

func envOrDefaultInt(key string, defaultVal int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return defaultVal
}

// consoleHostPortRange reads and validates the deployment-level Docker worker
// console host-port range. Missing values keep the historical 10000..20000
// range; malformed or out-of-range values fail Controller startup instead of
// silently returning to the defaults.
func consoleHostPortRange() (int, int, error) {
	minPort, err := consoleHostPortEnv("AGENTTEAMS_CONSOLE_HOST_PORT_MIN", backend.DefaultConsoleHostPortMin)
	if err != nil {
		return 0, 0, err
	}
	maxPort, err := consoleHostPortEnv("AGENTTEAMS_CONSOLE_HOST_PORT_MAX", backend.DefaultConsoleHostPortMax)
	if err != nil {
		return 0, 0, err
	}
	if minPort > maxPort {
		return 0, 0, fmt.Errorf("AGENTTEAMS_CONSOLE_HOST_PORT_MIN (%d) must be <= AGENTTEAMS_CONSOLE_HOST_PORT_MAX (%d)", minPort, maxPort)
	}
	return minPort, maxPort, nil
}

func consoleHostPortEnv(key string, defaultVal int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return defaultVal, nil
	}
	port, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer, got %q", key, raw)
	}
	if port < 1 || port > 65535 {
		return 0, fmt.Errorf("%s must be within 1..65535, got %d", key, port)
	}
	return port, nil
}

// parseKineEnabled parses AGENTTEAMS_KINE. Only an explicit off token
// disables kine; empty or unrecognized values keep it enabled so a typo
// cannot silently drop the embedded apiserver.
func parseKineEnabled(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "0", "false", "no":
		return false
	default:
		return true
	}
}

// parseAuthBackend parses AGENTTEAMS_AUTH_BACKEND. Empty or unrecognized
// values fall back to "auto" (the k8s-first selection); initAuth rejects
// an unknown backend explicitly so a typo cannot silently change the
// authentication authority.
func parseAuthBackend(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "k8s", "service", "auto":
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return "auto"
	}
}

// parseReconcilePollInterval parses AGENTTEAMS_RECONCILE_POLL_INTERVAL.
// Empty or invalid values keep the 15s default.
func parseReconcilePollInterval(v string) time.Duration {
	if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil && d > 0 {
		return d
	}
	return 15 * time.Second
}

func envBool(key string) bool {
	v := os.Getenv(key)
	return v == "1" || v == "true" || v == "True" || v == "TRUE"
}

func envBoolDefault(key string, defaultVal bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return defaultVal
	}
	return v == "1" || v == "true" || v == "True" || v == "TRUE"
}

// envOptionalBool returns nil when the env var is unset, so callers can
// distinguish "not configured" from "explicitly false".
func envOptionalBool(key string) *bool {
	v := os.Getenv(key)
	if v == "" {
		return nil
	}
	b := v == "1" || v == "true" || v == "True" || v == "TRUE"
	return &b
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func applyManagerSpec(cfg *Config, specJSON string) error {
	var spec managerSpecEnv
	if err := json.Unmarshal([]byte(specJSON), &spec); err != nil {
		return err
	}

	if spec.Model != "" {
		cfg.ManagerModel = spec.Model
	}
	if spec.Runtime != "" {
		cfg.ManagerRuntime = spec.Runtime
	}
	if spec.Image != "" {
		cfg.ManagerImage = spec.Image
	}
	if !agentResourcesEmpty(spec.Resources) {
		resources := spec.Resources
		cfg.ManagerSpecResources = &resources
	}
	if spec.Resources.Requests.CPU != "" {
		cfg.K8sManagerCPURequest = spec.Resources.Requests.CPU
	}
	if spec.Resources.Requests.Memory != "" {
		cfg.K8sManagerMemoryRequest = spec.Resources.Requests.Memory
	}
	if spec.Resources.Limits.CPU != "" {
		cfg.K8sManagerCPU = spec.Resources.Limits.CPU
	}
	if spec.Resources.Limits.Memory != "" {
		cfg.K8sManagerMemory = spec.Resources.Limits.Memory
	}

	return nil
}

func agentResourcesEmpty(r v1beta1.AgentResourceRequirements) bool {
	return r.Requests.CPU == "" &&
		r.Requests.Memory == "" &&
		r.Limits.CPU == "" &&
		r.Limits.Memory == ""
}

// extractHost returns the hostname from a URL (e.g. "http://agentteams-controller:8090" → "agentteams-controller").
func extractHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// replaceHost replaces the hostname in a URL while preserving scheme, port, and path.
func replaceHost(rawURL, newHost string) string {
	if rawURL == "" || newHost == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	if u.Port() != "" {
		u.Host = newHost + ":" + u.Port()
	} else {
		u.Host = newHost
	}
	return u.String()
}

// normalizeMinIOS3Endpoint rewrites a common misconfiguration: the S3/MinIO API
// is served on the object store port (9000 in AgentTeams), not the Higress HTTP
// gateway (8080). A URL like http://fs-local.agentteams.io:8080 breaks mc silently.
func normalizeMinIOS3Endpoint(raw string) string {
	if raw == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Port() != "8080" {
		return raw
	}
	hostname := u.Hostname()
	if hostname == "" {
		return raw
	}
	u.Host = hostname + ":9000"
	return u.String()
}

func (c *Config) MatrixConfig() matrix.Config {
	return matrix.Config{
		ServerURL:                    c.MatrixServerURL,
		Domain:                       c.MatrixDomain,
		RegistrationToken:            c.MatrixRegistrationToken,
		AdminUser:                    c.MatrixAdminUser,
		AdminPassword:                c.MatrixAdminPassword,
		E2EEEnabled:                  c.MatrixE2EE,
		AppServiceEnabled:            c.MatrixAppServiceEnabled,
		AppServiceID:                 c.MatrixAppServiceID,
		AppServiceToken:              c.MatrixAppServiceASToken,
		AppServiceHSToken:            c.MatrixAppServiceHSToken,
		AppServiceSenderLocalpart:    c.MatrixAppServiceSenderLocalpart,
		AppServiceUserNamespaceRegex: c.MatrixAppServiceUserNamespaceRegex,
		AppServicePushURL:            c.MatrixAppServicePushURL,
	}
}

func appServicePushURL(controllerURL string) string {
	controllerURL = strings.TrimRight(strings.TrimSpace(controllerURL), "/")
	if controllerURL == "" {
		return ""
	}
	return controllerURL
}

func (c *Config) GatewayConfig() gateway.Config {
	return gateway.Config{
		ConsoleURL:                c.HigressBaseURL,
		AdminUser:                 c.HigressAdminUser,
		AdminPassword:             c.HigressAdminPassword,
		AllowDefaultAdminFallback: c.KubeMode == "embedded",
		DataPlaneURL:              c.WorkerEnv.AIGatewayURL,
	}
}

func (c *Config) OSSConfig() oss.Config {
	accessKey := firstNonEmpty(os.Getenv("AGENTTEAMS_FS_ACCESS_KEY"), os.Getenv("AGENTTEAMS_MINIO_USER"))
	secretKey := firstNonEmpty(os.Getenv("AGENTTEAMS_FS_SECRET_KEY"), os.Getenv("AGENTTEAMS_MINIO_PASSWORD"))
	endpoint := firstNonEmpty(os.Getenv("AGENTTEAMS_FS_ENDPOINT"), c.WorkerEnv.FSEndpoint)
	if c.usesMinIOStorage() {
		endpoint = normalizeMinIOS3Endpoint(endpoint)
	}
	return oss.Config{
		StoragePrefix: c.OSSStoragePrefix,
		Bucket:        c.OSSBucket,
		Endpoint:      endpoint,
		AccessKey:     accessKey,
		SecretKey:     secretKey,
		// Caller-reachable origin for presigned downloads (#1501). It is an
		// operator-explicit external URL (ingress/domain), so it is used as
		// given — the internal-endpoint S3-port normalization must NOT
		// apply to it. Empty keeps presign disabled (501 presign_unsupported).
		PublicEndpoint: strings.TrimSpace(os.Getenv("AGENTTEAMS_FS_PUBLIC_ENDPOINT")),
	}
}

// ManagerAgentEnv returns environment variables that a standalone Manager Agent
// container needs to connect to the infrastructure services in the embedded
// controller container. These are passed via DockerBackend.Create.
func (c *Config) ManagerAgentEnv() map[string]string {
	env := map[string]string{}
	setIfNonEmpty := func(k, v string) {
		if v != "" {
			env[k] = v
		}
	}
	setIfNonEmpty("AGENTTEAMS_MINIO_USER", os.Getenv("AGENTTEAMS_MINIO_USER"))
	setIfNonEmpty("AGENTTEAMS_MINIO_PASSWORD", os.Getenv("AGENTTEAMS_MINIO_PASSWORD"))
	setIfNonEmpty("AGENTTEAMS_ADMIN_USER", c.MatrixAdminUser)
	setIfNonEmpty("AGENTTEAMS_REGISTRATION_TOKEN", c.MatrixRegistrationToken)
	setIfNonEmpty("AGENTTEAMS_AI_GATEWAY_ADMIN_URL", c.HigressBaseURL)
	setIfNonEmpty("AGENTTEAMS_MATRIX_URL", c.WorkerEnv.MatrixURL)
	// TH kernel adapter toggle: when set, manager/worker TeamHarness plugins call
	// the controller gateway (service path) instead of writing shared/*/meta.json.
	setIfNonEmpty("AGENTTEAMS_KERNEL_TASKFORGE", os.Getenv("AGENTTEAMS_KERNEL_TASKFORGE"))
	setIfNonEmpty("AGENTTEAMS_AI_GATEWAY_URL", c.WorkerEnv.AIGatewayURL)
	setIfNonEmpty("AGENTTEAMS_FS_ENDPOINT", c.WorkerEnv.FSEndpoint)
	setIfNonEmpty("AGENTTEAMS_FS_BUCKET", c.WorkerEnv.FSBucket)
	setIfNonEmpty("AGENTTEAMS_FS_ACCESS_KEY", firstNonEmpty(os.Getenv("AGENTTEAMS_FS_ACCESS_KEY"), os.Getenv("AGENTTEAMS_MINIO_USER")))
	setIfNonEmpty("AGENTTEAMS_FS_SECRET_KEY", firstNonEmpty(os.Getenv("AGENTTEAMS_FS_SECRET_KEY"), os.Getenv("AGENTTEAMS_MINIO_PASSWORD")))
	setIfNonEmpty("AGENTTEAMS_STORAGE_PREFIX", c.OSSStoragePrefix)
	setIfNonEmpty("AGENTTEAMS_MATRIX_DOMAIN", c.MatrixDomain)
	setIfNonEmpty("AGENTTEAMS_DEFAULT_MODEL", c.DefaultModel)
	setIfNonEmpty("AGENTTEAMS_EMBEDDING_MODEL", c.EmbeddingModel)
	setIfNonEmpty("AGENTTEAMS_LLM_PROVIDER", c.LLMProvider)
	setIfNonEmpty("AGENTTEAMS_LLM_API_KEY", c.LLMAPIKey)
	setIfNonEmpty("NPM_CONFIG_REGISTRY", c.WorkerEnv.NPMRegistry)
	if c.AIStreamIdleTimeoutSeconds > 0 {
		env["AGENTTEAMS_AI_STREAM_IDLE_TIMEOUT_SECONDS"] = strconv.Itoa(c.AIStreamIdleTimeoutSeconds)
	}
	setIfNonEmpty("AGENTTEAMS_ELEMENT_WEB_URL", c.ElementWebURL)
	if c.MatrixE2EE {
		env["AGENTTEAMS_MATRIX_E2EE"] = "1"
	}
	if c.WorkerEnv.MatrixDebug {
		env["AGENTTEAMS_MATRIX_DEBUG"] = "1"
	}
	if c.CMSTracesEnabled {
		env["AGENTTEAMS_CMS_TRACES_ENABLED"] = "1"
	}
	if c.CMSMetricsEnabled {
		env["AGENTTEAMS_CMS_METRICS_ENABLED"] = "1"
	}
	setIfNonEmpty("AGENTTEAMS_CMS_ENDPOINT", c.CMSEndpoint)
	setIfNonEmpty("AGENTTEAMS_CMS_LICENSE_KEY", c.CMSLicenseKey)
	setIfNonEmpty("AGENTTEAMS_CMS_PROJECT", c.CMSProject)
	setIfNonEmpty("AGENTTEAMS_CMS_WORKSPACE", c.CMSWorkspace)
	setIfNonEmpty("AGENTTEAMS_CMS_SERVICE_NAME", c.CMSServiceName)
	return env
}

func (c *Config) AgentConfig() agentconfig.Config {
	// Use WorkerEnv URLs (host-replaced in embedded mode) since openclaw.json
	// is consumed by worker containers, not the controller itself.
	matrixURL := c.MatrixServerURL
	aiGatewayURL := envOrDefault("AGENTTEAMS_AI_GATEWAY_URL", "http://aigw-local.agentteams.io:8080")
	if c.KubeMode == "embedded" {
		if c.WorkerEnv.MatrixURL != "" {
			matrixURL = c.WorkerEnv.MatrixURL
		}
		if c.WorkerEnv.AIGatewayURL != "" {
			aiGatewayURL = c.WorkerEnv.AIGatewayURL
		}
	}
	return agentconfig.Config{
		MatrixDomain:       c.MatrixDomain,
		MatrixServerURL:    matrixURL,
		AIGatewayURL:       aiGatewayURL,
		AdminUser:          c.MatrixAdminUser,
		DefaultModel:       c.DefaultModel,
		EmbeddingModel:     c.EmbeddingModel,
		Runtime:            c.Runtime,
		E2EEEnabled:        c.MatrixE2EE,
		ModelContextWindow: c.ModelContextWindow,
		ModelMaxTokens:     c.ModelMaxTokens,
		ModelVision:        c.ModelVision,
		ModelReasoning:     c.ModelReasoning,
		CMSTracesEnabled:   c.CMSTracesEnabled,
		CMSMetricsEnabled:  c.CMSMetricsEnabled,
		CMSEndpoint:        c.CMSEndpoint,
		CMSLicenseKey:      c.CMSLicenseKey,
		CMSProject:         c.CMSProject,
		CMSWorkspace:       c.CMSWorkspace,
		CMSServiceName:     c.CMSServiceName,
	}
}

// kineOffDefault reports whether AGENTTEAMS_KINE is explicitly set to an
// off token (off/0/false/no); empty or unrecognized values keep kine on.
func kineOffDefault() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AGENTTEAMS_KINE"))) {
	case "off", "0", "false", "no":
		return true
	default:
		return false
	}
}
