// Package config resolves agentteams-service configuration from the command
// line, the environment, and built-in defaults.
//
// Precedence (highest first): command-line flag > environment variable
// (AGENTTEAMS_SERVICE_*) > default. R1 intentionally does not support YAML
// file configuration (独立 go.mod、独立进程).
package config

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/mfgraph"
)

// EnvPrefix is the environment variable prefix for all service settings.
const EnvPrefix = "AGENTTEAMS_SERVICE"

// Frozen values — not operator-tunable. Consumed by auth (token
// review cache) and later slices; kept here as the single source.
const (
	ReviewCacheTTL    = 60 * time.Second // token-review 按 jti 缓存 60s
	IdempotencyTTL    = 24 * time.Hour   // idempotency_keys 保留 24h
	ReplayWindow      = 5 * time.Minute  // X-AT-Timestamp ±5min 重放窗
	LeaseTTL          = 30 * time.Second // kernel:upgrade 租约时长
	MaxOutboxAttempts = 5                // 5 次死信
	OutboxBackoffBase = 5 * time.Second  // 指数退避 5s*2^(n-1)
	OutboxBackoffCap  = 5 * time.Minute
)

const (
	EnvListenAddr           = EnvPrefix + "_LISTEN_ADDR"
	EnvUDS                  = EnvPrefix + "_UDS"
	EnvEnabled              = EnvPrefix + "_ENABLED"
	EnvServiceID            = EnvPrefix + "_SERVICE_ID"
	EnvResDSN               = EnvPrefix + "_RES_DSN"
	EnvOpsDSN               = EnvPrefix + "_OPS_DSN"
	EnvWorkDSN              = EnvPrefix + "_WORK_DSN"
	EnvCfgDSN               = EnvPrefix + "_CFG_DSN"
	EnvClaimsSecret         = EnvPrefix + "_CLAIMS_SECRET"
	EnvClaimsSecretPrevious = EnvPrefix + "_CLAIMS_SECRET_PREVIOUS"
	EnvClaimsAudience       = EnvPrefix + "_CLAIMS_AUDIENCE"
	EnvClaimsV0Disabled     = EnvPrefix + "_CLAIMS_V0_DISABLED"
	// EnvAuthSecret signs/verifies R3-2 P3 (0.5b) subject tokens on the
	// /internal/v1/identity face. Empty disables the identity face
	// (verify/issue return 503); the controller then cannot use
	// AGENTTEAMS_AUTH_BACKEND=service.
	EnvAuthSecret = EnvPrefix + "_AUTH_SECRET"
	// Session plane (sess schema): the feature flag keeps the first slice
	// rollback-safe; enabling it requires SESS_DSN (same DB instance, new
	// schema, separate pool/migration line).
	EnvSessEnabled          = EnvPrefix + "_SESS_ENABLED"
	EnvSessDSN              = EnvPrefix + "_SESS_DSN"
	EnvControllerURL        = EnvPrefix + "_CONTROLLER_URL"
	EnvInternalToken        = EnvPrefix + "_INTERNAL_TOKEN"
	EnvDefaultWorkerRuntime = EnvPrefix + "_DEFAULT_WORKER_RUNTIME"
	EnvDefaultModel         = EnvPrefix + "_DEFAULT_MODEL"
	EnvOutboxInterval       = EnvPrefix + "_OUTBOX_INTERVAL"
	EnvSchedulerEnabled     = EnvPrefix + "_SCHEDULER_ENABLED"
	EnvSchedulerInterval    = EnvPrefix + "_SCHEDULER_INTERVAL"
	EnvSchedulerGrace       = EnvPrefix + "_SCHEDULER_GRACE"
	EnvModulesEnabled       = EnvPrefix + "_MODULES_ENABLED"
	EnvModulesDir           = EnvPrefix + "_MODULES_DIR"
	EnvModulesTrustedKey    = EnvPrefix + "_MODULES_TRUSTED_KEY"
	EnvModulesChannels      = EnvPrefix + "_MODULES_CHANNELS"
	EnvNotifyChannel        = EnvPrefix + "_NOTIFY_DEFAULT_CHANNEL"
	EnvNotifyTarget         = EnvPrefix + "_NOTIFY_DEFAULT_TARGET"
	EnvTaskForgeSupervised  = EnvPrefix + "_TASKFORGE_SUPERVISED"
	EnvTaskForgeBin         = EnvPrefix + "_TASKFORGE_BIN"
	EnvModuleSocketDir      = EnvPrefix + "_MODULE_SOCKET_DIR"
	EnvProtocolEnforce      = EnvPrefix + "_PROTOCOL_ENFORCE"
	EnvReadThrough          = EnvPrefix + "_READ_THROUGH"
	EnvLogLevel             = EnvPrefix + "_LOG_LEVEL"
	EnvShutdownTimeout      = EnvPrefix + "_SHUTDOWN_TIMEOUT"
	EnvPowerContextEnabled  = EnvPrefix + "_POWERCONTEXT_ENABLED"
	EnvPowerContextProxy    = EnvPrefix + "_POWERCONTEXT_PROXY_ENABLED"
	EnvPowerContextActor    = EnvPrefix + "_POWERCONTEXT_REQUIRE_ACTOR"
	EnvPowerContextDir      = EnvPrefix + "_POWERCONTEXT_DIR"
	EnvPowerContextPython   = EnvPrefix + "_POWERCONTEXT_PYTHON"
	EnvPowerContextSocket   = EnvPrefix + "_POWERCONTEXT_SOCKET"
	EnvMemoryGateway        = EnvPrefix + "_MEMORY_GATEWAY_ENABLED"
	// PowerContext's own database env (not a service DSN): the adapter
	// passes POWERCONTEXT_* through to the pinned PC Server. The service
	// validates them at boot so a missing config never silently falls back
	// to PC's SQLite default.
	EnvPowerContextDatabaseKind = "POWERCONTEXT_SERVER_DATABASE_KIND"
	EnvPowerContextDatabaseURL  = "POWERCONTEXT_SERVER_DATABASE_URL"
	// MFGraph module wiring (M1.0a). All default off: without
	// MFGRAPH_ENABLED the boot path is byte-for-byte the previous one.
	EnvMFGraphEnabled          = EnvPrefix + "_MFGRAPH_ENABLED"
	EnvMFGraphPublisherEnabled = EnvPrefix + "_MFGRAPH_PUBLISHER_ENABLED"
	EnvMFGraphDSN              = EnvPrefix + "_MFGRAPH_DSN"
	EnvMFGraphOpsDSN           = EnvPrefix + "_MFGRAPH_OPS_DSN"
	EnvMFGraphDataDir          = EnvPrefix + "_MFGRAPH_DATA_DIR"
	EnvMFGraphTenantID         = EnvPrefix + "_MFGRAPH_TENANT_ID"
	EnvMFGraphSocket           = EnvPrefix + "_MFGRAPH_SOCKET"
	EnvMFGraphInternalToken    = EnvPrefix + "_MFGRAPH_INTERNAL_TOKEN"
	EnvMFGraphPublishInterval  = EnvPrefix + "_MFGRAPH_PUBLISHER_INTERVAL"
	EnvMFGraphReadyInterval    = EnvPrefix + "_MFGRAPH_READY_INTERVAL"
)

// Defaults applied when neither flag nor environment variable is set.
const (
	DefaultListenAddr      = ":8080"
	DefaultLogLevel        = "info"
	DefaultShutdownTimeout = 15 * time.Second
	// DefaultWorkerRuntime is the service-side mirror of the controller's
	// defaultWorkerRuntime (ResolveRuntime fallback, interface.go:91).
	DefaultWorkerRuntime = "openclaw"
	// DefaultOutboxInterval is the dispatcher poll period (R1 value).
	DefaultOutboxInterval = 5 * time.Second
	// DefaultSchedulerInterval is the task scheduler tick period (T5).
	DefaultSchedulerInterval = 10 * time.Second
	// DefaultSchedulerGrace is the cron/interval misfire grace (23 §1).
	DefaultSchedulerGrace = 10 * time.Minute
	// DefaultModulesDir is the kernel module install root (55 §3).
	DefaultModulesDir = "/var/lib/agentteams/modules"
	// DefaultServiceID identifies the instance in ops.upgrade_leases and
	// audit rows when AGENTTEAMS_SERVICE_SERVICE_ID is not set.
	DefaultServiceID = "agentteams-service"
	// DefaultMFGraphDataDir is the MFGraph module's local storage directory.
	DefaultMFGraphDataDir = "/data/mfgraph"
	// DefaultMFGraphTenantID is the fixed single-tenant ULID of the MFGraph
	// deployment (memo §2.2; it becomes a storage path, so it is frozen).
	DefaultMFGraphTenantID = "01M7MT9K23WZC95EECHGDBSYH7"
	// DefaultMFGraphPublishInterval is the ops.module_outbox poll period.
	DefaultMFGraphPublishInterval = 2 * time.Second
	// DefaultMFGraphReadyInterval is the module /readyz monitor period.
	DefaultMFGraphReadyInterval = 30 * time.Second
	// PowerContext is shipped in the service image: adapter.py plus the
	// pinned wheel installed under /usr/local/bin/python3.
	DefaultPowerContextDir    = "/opt/agentteams/powercontext"
	DefaultPowerContextPython = "/usr/local/bin/python3"
	DefaultPowerContextSocket = "/run/agentteams/modules/powercontext/powercontext.sock"
)

// Config holds the resolved service configuration.
type Config struct {
	// ListenAddr is the TCP listen address for the public HTTP face.
	ListenAddr string
	// UDS is the Unix domain socket path for the internal health face.
	// Empty means the UDS face is disabled.
	UDS string
	// Enabled switches the service API on (dual mode):
	// disabled (default) = the controller's current state, the service
	// boots nothing and exits 0; enabled = the 5 public worker routes are
	// served.
	Enabled bool
	// ServiceID identifies this instance (upgrade lease holder, audit
	// correlation). Default: DefaultServiceID.
	ServiceID string
	// ResDSN is the seekdb/OceanBase DSN (MySQL-compatible protocol) for the res schema.
	// Required when Enabled. No default: credentials from the environment.
	ResDSN string
	// OpsDSN is the seekdb/OceanBase DSN (MySQL-compatible protocol) for the ops schema.
	// Required when Enabled. No default.
	OpsDSN string
	// WorkDSN is the MySQL/OceanBase DSN for the work schema (task module).
	// Optional: empty leaves the task module disabled and skips work
	// migrations. No default.
	WorkDSN string
	// CfgDSN is the MySQL/OceanBase DSN for the cfg schema (config module).
	// Optional: empty leaves the config module disabled and skips cfg
	// migrations. No default.
	CfgDSN string
	// ClaimsSecret verifies the controller's X-Atf-Signature claims on the
	// internal task routes. Required when WorkDSN is set.
	ClaimsSecret string
	// AuthSecret signs and verifies at1. subject tokens for the
	// /internal/v1/identity face (R3-2 P3). Optional: empty leaves the
	// identity face disabled (503) and the controller's service auth
	// backend unavailable; k8s auth is unaffected.
	AuthSecret string
	// ClaimsSecretPrevious is the overlapping key during rotation (optional).
	ClaimsSecretPrevious string
	// ClaimsAudience is the v1 audience this service accepts (default
	// "agentteams-service"); legacy v0 claims carry no audience.
	ClaimsAudience string
	// ClaimsV0Disabled rejects the legacy v0 claims fallback (v0 has no
	// audience binding and no replay check). Default false keeps the
	// fallback for emitters still signing v0; set true once every emitter
	// signs v1 (AGENTTEAMS_CLAIMS_V0_DISABLED).
	ClaimsV0Disabled bool
	// SessEnabled enables the session plane (sess schema + migrations).
	// Default false keeps the boot path unchanged; when true SessDSN is
	// required and boot fails closed when it is missing.
	SessEnabled bool
	// SessDSN is the MySQL/OceanBase DSN for the sess schema (session
	// transcript ledger). Ignored while SessEnabled is false.
	SessDSN string
	// ControllerURL is the base URL of agentteams-controller's internal
	// API (token-review / provision / deprovision / execution).
	// Required when Enabled.
	ControllerURL string
	// InternalToken is the shared secret for service<->controller internal
	// calls. Required when Enabled.
	InternalToken string
	// DefaultWorkerRuntime mirrors the controller's defaultWorkerRuntime
	// (applied when the create request omits runtime).
	DefaultWorkerRuntime string
	// DefaultModel mirrors the controller's defaultWorkerModel (applied
	// when the create request omits model). Empty = no service-side default.
	DefaultModel string
	// ReadThrough is a dormant transition escape hatch: reads are served from
	// the service DB (the business read authority under R2/R3), and this is
	// false by default. Setting it true only asks the GET/list paths to
	// refresh teams/humans from the controller first; it has no effect unless
	// cmd/agentteams-service explicitly wires the refresh hooks (it currently
	// does not, to avoid a controller loop after the read cutover).
	ReadThrough bool
	// OutboxInterval is the outbox dispatcher poll period.
	OutboxInterval time.Duration
	// SchedulerEnabled starts the task scheduler/scanner loop (T5/T6).
	SchedulerEnabled bool
	// SchedulerInterval is the tick period.
	SchedulerInterval time.Duration
	// SchedulerGrace is the misfire grace.
	SchedulerGrace time.Duration
	// ModulesEnabled exposes /internal/v1/self/* and the module manager.
	ModulesEnabled bool
	// ModulesDir is the versioned module install root.
	ModulesDir string
	// ModulesTrustedKey is an optional base64 ed25519 public key path; when
	// set, bundles must carry a valid bundle.sig.
	ModulesTrustedKey string
	// ModulesChannels restricts installable module channels (empty = all).
	ModulesChannels []string
	// NotifyDefaultChannel/Target route outbox events with no explicit route
	// (empty channel = durable queue for an external adapter).
	NotifyDefaultChannel string
	NotifyDefaultTarget  string
	// TaskForgeSupervised runs the task module as a supervised UDS process
	// instead of mounting the handlers in-process (task/v1 design).
	TaskForgeSupervised bool
	// ProtocolEnforce enables the upstream review/decision gates.
	ProtocolEnforce bool
	// TaskForgeBin is the module binary path (default: found in PATH).
	TaskForgeBin string
	// ModuleSocketDir is the UDS directory for supervised modules.
	ModuleSocketDir string
	// ModulesChannelsRaw is the comma-separated flag/env input.
	ModulesChannelsRaw string
	// LogLevel is one of debug, info, warn, error.
	LogLevel string
	// ShutdownTimeout bounds graceful shutdown (HTTP drain + module stop + DB close).
	ShutdownTimeout time.Duration
	// PowerContextEnabled starts the PC adapter as a kernel module.
	PowerContextEnabled bool
	// PowerContextProxyEnabled mounts the exact internal /internal/v1/mem
	// allowlist. The caller is the internal token holder; this does not yet
	// resolve actor ACL/anchor scopes.
	PowerContextProxyEnabled bool
	// PowerContextRequireActor requires X-AT-Actor-* headers and checks that
	// the actor's anchor scope equals the request scope_id.
	PowerContextRequireActor bool
	// PowerContextDir is the module directory containing adapter.py.
	PowerContextDir string
	// PowerContextPython is the absolute Python executable for the pinned PC venv.
	PowerContextPython string
	// PowerContextSocket is the absolute UDS path for the PC server.
	PowerContextSocket string
	// PowerContextDatabaseKind/URL are PowerContext's own SQLAlchemy
	// database settings, read and validated here so the service refuses to
	// start with PC's SQLite default. They are not a service DSN and are
	// never derived from MEM/OPS.
	PowerContextDatabaseKind string
	PowerContextDatabaseURL  string
	// MemoryGatewayEnabled mounts the memory gateway routes under
	// /internal/v1/mem/* (internal face only; actor authz via claims).
	// Requires the ops DSN and a non-empty claims secret (validated at boot).
	// Content operations use the PowerContext module proxy when
	// PowerContextProxyEnabled is set and answer an honest 503 otherwise.
	// Default false.
	MemoryGatewayEnabled bool
	// MFGraphEnabled wires the MFGraph module (MFGraph M1.0a -): its
	// migration env, supervised process, /internal/v1/mfgraph/ proxy and
	// readiness monitor. Default false = previous boot path unchanged.
	MFGraphEnabled bool
	// MFGraphPublisherEnabled additionally starts the ops.module_outbox
	// minimum publisher .
	MFGraphPublisherEnabled bool
	// MFGraphDSN is the mfgraph schema DSN (go-sql-driver format).
	MFGraphDSN string
	// MFGraphOpsDSN is the module's outbox-write connection; empty reuses
	// OpsDSN (the account then needs INSERT on ops.module_outbox).
	MFGraphOpsDSN string
	// MFGraphDataDir is the module's local storage directory.
	MFGraphDataDir string
	// MFGraphTenantID is the fixed tenant ULID injected into the module.
	MFGraphTenantID string
	// MFGraphSocket is the absolute module UDS path.
	MFGraphSocket string
	// MFGraphInternalToken is an optional fixed module token (dev/acceptance
	// convenience); empty = per-boot random.
	MFGraphInternalToken string
	// MFGraphPublishInterval is the ops.module_outbox poll period.
	MFGraphPublishInterval time.Duration
	// MFGraphReadyInterval is the module /readyz monitor period.
	MFGraphReadyInterval time.Duration
}

// Load resolves the configuration from args (command line, without program
// name), the environment, and defaults, in that precedence order.
func Load(args []string) (*Config, error) {
	cfg := &Config{
		ListenAddr:               DefaultListenAddr,
		LogLevel:                 DefaultLogLevel,
		ShutdownTimeout:          DefaultShutdownTimeout,
		ReadThrough:              false,
		PowerContextEnabled:      true,
		PowerContextProxyEnabled: true,
		PowerContextDir:          DefaultPowerContextDir,
		PowerContextPython:       DefaultPowerContextPython,
		PowerContextSocket:       DefaultPowerContextSocket,
	}

	cfg.ServiceID = DefaultServiceID
	cfg.DefaultWorkerRuntime = DefaultWorkerRuntime
	cfg.OutboxInterval = DefaultOutboxInterval
	cfg.SchedulerInterval = DefaultSchedulerInterval
	cfg.SchedulerGrace = DefaultSchedulerGrace
	cfg.ModulesDir = DefaultModulesDir
	cfg.TaskForgeBin = "taskforge"
	cfg.ModuleSocketDir = "/run/agentteams/modules"
	cfg.MFGraphDataDir = DefaultMFGraphDataDir
	cfg.MFGraphTenantID = DefaultMFGraphTenantID
	cfg.MFGraphPublishInterval = DefaultMFGraphPublishInterval
	cfg.MFGraphReadyInterval = DefaultMFGraphReadyInterval

	fs := flag.NewFlagSet("agentteams-service", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&cfg.ListenAddr, "listen-addr", cfg.ListenAddr, "TCP listen address (env "+EnvListenAddr+")")
	fs.StringVar(&cfg.UDS, "uds", cfg.UDS, "Unix socket path for the internal health face, empty to disable (env "+EnvUDS+")")
	fs.BoolVar(&cfg.Enabled, "enabled", cfg.Enabled, "serve the public worker API (G1 dual mode; env "+EnvEnabled+")")
	fs.StringVar(&cfg.ServiceID, "service-id", cfg.ServiceID, "instance identity for lease/audit (env "+EnvServiceID+")")
	fs.StringVar(&cfg.ResDSN, "res-dsn", cfg.ResDSN, "MySQL DSN for the res schema, required when enabled (env "+EnvResDSN+")")
	fs.StringVar(&cfg.OpsDSN, "ops-dsn", cfg.OpsDSN, "MySQL DSN for the ops schema, required when enabled (env "+EnvOpsDSN+")")
	fs.StringVar(&cfg.WorkDSN, "work-dsn", cfg.WorkDSN, "MySQL DSN for the work schema (task module), optional (env "+EnvWorkDSN+")")
	fs.StringVar(&cfg.CfgDSN, "cfg-dsn", cfg.CfgDSN, "MySQL DSN for the cfg schema (config module), optional (env "+EnvCfgDSN+")")
	fs.StringVar(&cfg.ClaimsSecret, "claims-secret", cfg.ClaimsSecret, "HMAC secret for controller task claims, required with work-dsn (env "+EnvClaimsSecret+")")
	fs.StringVar(&cfg.ClaimsSecretPrevious, "claims-secret-previous", cfg.ClaimsSecretPrevious, "previous HMAC secret during rotation (env "+EnvClaimsSecretPrevious+")")
	fs.StringVar(&cfg.AuthSecret, "auth-secret", cfg.AuthSecret, "HMAC secret for at1. subject tokens (env "+EnvAuthSecret+")")
	fs.StringVar(&cfg.ClaimsAudience, "claims-audience", cfg.ClaimsAudience, "v1 claims audience, default agentteams-service (env "+EnvClaimsAudience+")")
	fs.BoolVar(&cfg.ClaimsV0Disabled, "claims-v0-disabled", cfg.ClaimsV0Disabled, "reject legacy v0 claims fallback (env "+EnvClaimsV0Disabled+")")
	fs.BoolVar(&cfg.SessEnabled, "sess-enabled", cfg.SessEnabled, "enable the session plane sess schema (env "+EnvSessEnabled+")")
	fs.StringVar(&cfg.SessDSN, "sess-dsn", cfg.SessDSN, "MySQL DSN for the sess schema, required with --sess-enabled (env "+EnvSessDSN+")")
	fs.StringVar(&cfg.ControllerURL, "controller-url", cfg.ControllerURL, "controller internal API base URL, required when enabled (env "+EnvControllerURL+")")
	fs.StringVar(&cfg.InternalToken, "internal-token", cfg.InternalToken, "service<->controller shared secret, required when enabled (env "+EnvInternalToken+")")
	fs.StringVar(&cfg.DefaultWorkerRuntime, "default-worker-runtime", cfg.DefaultWorkerRuntime, "runtime applied when a create request omits it (env "+EnvDefaultWorkerRuntime+")")
	fs.StringVar(&cfg.DefaultModel, "default-model", cfg.DefaultModel, "model applied when a create request omits it (env "+EnvDefaultModel+")")
	fs.BoolVar(&cfg.ReadThrough, "read-through", cfg.ReadThrough, "dormant transition escape hatch: refresh teams/humans from controller on reads; reads are DB-only by default (env "+EnvReadThrough+")")
	fs.DurationVar(&cfg.OutboxInterval, "outbox-interval", cfg.OutboxInterval, "outbox dispatcher poll period (env "+EnvOutboxInterval+")")
	fs.BoolVar(&cfg.SchedulerEnabled, "scheduler-enabled", cfg.SchedulerEnabled, "start the task scheduler/scanner (env "+EnvSchedulerEnabled+")")
	fs.DurationVar(&cfg.SchedulerInterval, "scheduler-interval", cfg.SchedulerInterval, "scheduler tick period (env "+EnvSchedulerInterval+")")
	fs.DurationVar(&cfg.SchedulerGrace, "scheduler-grace", cfg.SchedulerGrace, "scheduler misfire grace (env "+EnvSchedulerGrace+")")
	fs.BoolVar(&cfg.ModulesEnabled, "modules-enabled", cfg.ModulesEnabled, "expose the kernel module manager (env "+EnvModulesEnabled+")")
	fs.StringVar(&cfg.ModulesDir, "modules-dir", cfg.ModulesDir, "module install root (env "+EnvModulesDir+")")
	fs.StringVar(&cfg.ModulesTrustedKey, "modules-trusted-key", cfg.ModulesTrustedKey, "ed25519 public key for bundle signatures (env "+EnvModulesTrustedKey+")")
	fs.StringVar(&cfg.ModulesChannelsRaw, "modules-channels", cfg.ModulesChannelsRaw, "allowed module channels, comma separated (env "+EnvModulesChannels+")")
	fs.StringVar(&cfg.NotifyDefaultChannel, "notify-default-channel", cfg.NotifyDefaultChannel, "default notification channel: webhook|log|queue (env "+EnvNotifyChannel+")")
	fs.StringVar(&cfg.NotifyDefaultTarget, "notify-default-target", cfg.NotifyDefaultTarget, "default notification target (env "+EnvNotifyTarget+")")
	fs.BoolVar(&cfg.TaskForgeSupervised, "taskforge-supervised", cfg.TaskForgeSupervised, "run taskforge as a supervised UDS process (env "+EnvTaskForgeSupervised+")")
	fs.StringVar(&cfg.TaskForgeBin, "taskforge-bin", cfg.TaskForgeBin, "taskforge module binary (env "+EnvTaskForgeBin+")")
	fs.StringVar(&cfg.ModuleSocketDir, "module-socket-dir", cfg.ModuleSocketDir, "module UDS directory (env "+EnvModuleSocketDir+")")
	fs.BoolVar(&cfg.ProtocolEnforce, "protocol-enforce", cfg.ProtocolEnforce, "enforce upstream W2 review/decision gates (env "+EnvProtocolEnforce+")")
	fs.StringVar(&cfg.LogLevel, "log-level", cfg.LogLevel, "log level: debug|info|warn|error (env "+EnvLogLevel+")")
	fs.DurationVar(&cfg.ShutdownTimeout, "shutdown-timeout", cfg.ShutdownTimeout, "graceful shutdown deadline (env "+EnvShutdownTimeout+")")
	fs.BoolVar(&cfg.PowerContextEnabled, "powercontext-enabled", cfg.PowerContextEnabled, "start the PowerContext module (env "+EnvPowerContextEnabled+")")
	fs.BoolVar(&cfg.PowerContextProxyEnabled, "powercontext-proxy-enabled", cfg.PowerContextProxyEnabled, "mount the exact PowerContext internal proxy (env "+EnvPowerContextProxy+")")
	fs.BoolVar(&cfg.PowerContextRequireActor, "powercontext-require-actor", cfg.PowerContextRequireActor, "require X-AT-Actor-* for PowerContext scope (env "+EnvPowerContextActor+")")
	fs.StringVar(&cfg.PowerContextDir, "powercontext-dir", cfg.PowerContextDir, "PowerContext module directory (env "+EnvPowerContextDir+")")
	fs.StringVar(&cfg.PowerContextPython, "powercontext-python", cfg.PowerContextPython, "absolute PowerContext Python (env "+EnvPowerContextPython+")")
	fs.StringVar(&cfg.PowerContextSocket, "powercontext-socket", cfg.PowerContextSocket, "absolute PowerContext UDS (env "+EnvPowerContextSocket+")")
	fs.BoolVar(&cfg.MemoryGatewayEnabled, "memory-gateway-enabled", cfg.MemoryGatewayEnabled, "mount the internal memory gateway under /internal/v1/mem (env "+EnvMemoryGateway+")")
	fs.BoolVar(&cfg.MFGraphEnabled, "mfgraph-enabled", cfg.MFGraphEnabled, "wire the supervised MFGraph module (env "+EnvMFGraphEnabled+")")
	fs.BoolVar(&cfg.MFGraphPublisherEnabled, "mfgraph-publisher-enabled", cfg.MFGraphPublisherEnabled, "run the ops.module_outbox publisher (env "+EnvMFGraphPublisherEnabled+")")
	fs.StringVar(&cfg.MFGraphDSN, "mfgraph-dsn", cfg.MFGraphDSN, "MFGraph module DSN (env "+EnvMFGraphDSN+")")
	fs.StringVar(&cfg.MFGraphOpsDSN, "mfgraph-ops-dsn", cfg.MFGraphOpsDSN, "MFGraph outbox-write DSN; empty reuses ops-dsn (env "+EnvMFGraphOpsDSN+")")
	fs.StringVar(&cfg.MFGraphDataDir, "mfgraph-data-dir", cfg.MFGraphDataDir, "MFGraph local storage directory (env "+EnvMFGraphDataDir+")")
	fs.StringVar(&cfg.MFGraphTenantID, "mfgraph-tenant-id", cfg.MFGraphTenantID, "MFGraph fixed tenant ULID (env "+EnvMFGraphTenantID+")")
	fs.StringVar(&cfg.MFGraphSocket, "mfgraph-socket", cfg.MFGraphSocket, "MFGraph module UDS path (env "+EnvMFGraphSocket+")")
	fs.StringVar(&cfg.MFGraphInternalToken, "mfgraph-internal-token", cfg.MFGraphInternalToken, "fixed MFGraph module token; empty = random per boot (env "+EnvMFGraphInternalToken+")")
	fs.DurationVar(&cfg.MFGraphPublishInterval, "mfgraph-publisher-interval", cfg.MFGraphPublishInterval, "ops.module_outbox poll period (env "+EnvMFGraphPublishInterval+")")
	fs.DurationVar(&cfg.MFGraphReadyInterval, "mfgraph-ready-interval", cfg.MFGraphReadyInterval, "MFGraph /readyz monitor period (env "+EnvMFGraphReadyInterval+")")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	// Flags explicitly set on the command line win over the environment.
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	if v, ok := envIfNotSet(explicit, "listen-addr", EnvListenAddr); ok {
		cfg.ListenAddr = v
	}
	if v, ok := envIfNotSet(explicit, "uds", EnvUDS); ok {
		cfg.UDS = v
	}
	if v, ok := envIfNotSet(explicit, "enabled", EnvEnabled); ok {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			cfg.Enabled = true
		case "0", "false", "no", "off":
			cfg.Enabled = false
		default:
			return nil, fmt.Errorf("%s=%q: must be a boolean (true|false|1|0)", EnvEnabled, v)
		}
	}
	if v, ok := envIfNotSet(explicit, "service-id", EnvServiceID); ok {
		cfg.ServiceID = v
	}
	if v, ok := envIfNotSet(explicit, "res-dsn", EnvResDSN); ok {
		cfg.ResDSN = v
	}
	if v, ok := envIfNotSet(explicit, "ops-dsn", EnvOpsDSN); ok {
		cfg.OpsDSN = v
	}
	if v, ok := envIfNotSet(explicit, "work-dsn", EnvWorkDSN); ok {
		cfg.WorkDSN = v
	}
	if v, ok := envIfNotSet(explicit, "cfg-dsn", EnvCfgDSN); ok {
		cfg.CfgDSN = v
	}
	if v, ok := envIfNotSet(explicit, "claims-secret", EnvClaimsSecret); ok {
		cfg.ClaimsSecret = v
	}
	if v, ok := envIfNotSet(explicit, "auth-secret", EnvAuthSecret); ok {
		cfg.AuthSecret = v
	}
	if v, ok := envIfNotSet(explicit, "claims-secret-previous", EnvClaimsSecretPrevious); ok {
		cfg.ClaimsSecretPrevious = v
	}
	if v, ok := envIfNotSet(explicit, "claims-audience", EnvClaimsAudience); ok {
		cfg.ClaimsAudience = v
	}
	if v, ok := envIfNotSet(explicit, "claims-v0-disabled", EnvClaimsV0Disabled); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", EnvClaimsV0Disabled, v, err)
		}
		cfg.ClaimsV0Disabled = b
	}
	if v, ok := envIfNotSet(explicit, "sess-enabled", EnvSessEnabled); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", EnvSessEnabled, v, err)
		}
		cfg.SessEnabled = b
	}
	if v, ok := envIfNotSet(explicit, "sess-dsn", EnvSessDSN); ok {
		cfg.SessDSN = v
	}
	if v, ok := envIfNotSet(explicit, "controller-url", EnvControllerURL); ok {
		cfg.ControllerURL = v
	}
	if v, ok := envIfNotSet(explicit, "internal-token", EnvInternalToken); ok {
		cfg.InternalToken = v
	}
	if v, ok := envIfNotSet(explicit, "default-worker-runtime", EnvDefaultWorkerRuntime); ok {
		cfg.DefaultWorkerRuntime = v
	}
	if v, ok := envIfNotSet(explicit, "default-model", EnvDefaultModel); ok {
		cfg.DefaultModel = v
	}
	if v, ok := envIfNotSet(explicit, "read-through", EnvReadThrough); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", EnvReadThrough, v, err)
		}
		cfg.ReadThrough = b
	}
	if v, ok := envIfNotSet(explicit, "outbox-interval", EnvOutboxInterval); ok {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", EnvOutboxInterval, v, err)
		}
		cfg.OutboxInterval = d
	}
	if v, ok := envIfNotSet(explicit, "scheduler-enabled", EnvSchedulerEnabled); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", EnvSchedulerEnabled, v, err)
		}
		cfg.SchedulerEnabled = b
	}
	if v, ok := envIfNotSet(explicit, "scheduler-interval", EnvSchedulerInterval); ok {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", EnvSchedulerInterval, v, err)
		}
		cfg.SchedulerInterval = d
	}
	if v, ok := envIfNotSet(explicit, "scheduler-grace", EnvSchedulerGrace); ok {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", EnvSchedulerGrace, v, err)
		}
		cfg.SchedulerGrace = d
	}
	if v, ok := envIfNotSet(explicit, "modules-enabled", EnvModulesEnabled); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", EnvModulesEnabled, v, err)
		}
		cfg.ModulesEnabled = b
	}
	if v, ok := envIfNotSet(explicit, "modules-dir", EnvModulesDir); ok {
		cfg.ModulesDir = v
	}
	if v, ok := envIfNotSet(explicit, "modules-trusted-key", EnvModulesTrustedKey); ok {
		cfg.ModulesTrustedKey = v
	}
	if v, ok := envIfNotSet(explicit, "modules-channels", EnvModulesChannels); ok {
		cfg.ModulesChannelsRaw = v
	}
	if v, ok := envIfNotSet(explicit, "notify-default-channel", EnvNotifyChannel); ok {
		cfg.NotifyDefaultChannel = v
	}
	if v, ok := envIfNotSet(explicit, "notify-default-target", EnvNotifyTarget); ok {
		cfg.NotifyDefaultTarget = v
	}
	if v, ok := envIfNotSet(explicit, "taskforge-supervised", EnvTaskForgeSupervised); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", EnvTaskForgeSupervised, v, err)
		}
		cfg.TaskForgeSupervised = b
	}
	if v, ok := envIfNotSet(explicit, "taskforge-bin", EnvTaskForgeBin); ok {
		cfg.TaskForgeBin = v
	}
	if v, ok := envIfNotSet(explicit, "module-socket-dir", EnvModuleSocketDir); ok {
		cfg.ModuleSocketDir = v
	}
	if v, ok := envIfNotSet(explicit, "protocol-enforce", EnvProtocolEnforce); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", EnvProtocolEnforce, v, err)
		}
		cfg.ProtocolEnforce = b
	}
	for _, ch := range strings.Split(cfg.ModulesChannelsRaw, ",") {
		if ch = strings.TrimSpace(ch); ch != "" {
			cfg.ModulesChannels = append(cfg.ModulesChannels, ch)
		}
	}
	if v, ok := envIfNotSet(explicit, "log-level", EnvLogLevel); ok {
		cfg.LogLevel = v
	}
	if v, ok := envIfNotSet(explicit, "shutdown-timeout", EnvShutdownTimeout); ok {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", EnvShutdownTimeout, v, err)
		}
		cfg.ShutdownTimeout = d
	}
	if v, ok := envIfNotSet(explicit, "powercontext-enabled", EnvPowerContextEnabled); ok {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			cfg.PowerContextEnabled = true
		case "0", "false", "no", "off":
			cfg.PowerContextEnabled = false
		default:
			return nil, fmt.Errorf("%s=%q: must be a boolean (true|false|1|0)", EnvPowerContextEnabled, v)
		}
	}
	if v, ok := envIfNotSet(explicit, "powercontext-proxy-enabled", EnvPowerContextProxy); ok {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			cfg.PowerContextProxyEnabled = true
		case "0", "false", "no", "off":
			cfg.PowerContextProxyEnabled = false
		default:
			return nil, fmt.Errorf("%s=%q: must be a boolean (true|false|1|0)", EnvPowerContextProxy, v)
		}
	}
	if v, ok := envIfNotSet(explicit, "memory-gateway-enabled", EnvMemoryGateway); ok {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			cfg.MemoryGatewayEnabled = true
		case "0", "false", "no", "off":
			cfg.MemoryGatewayEnabled = false
		default:
			return nil, fmt.Errorf("%s=%q: must be a boolean (true|false|1|0)", EnvMemoryGateway, v)
		}
	}
	if v, ok := envIfNotSet(explicit, "powercontext-require-actor", EnvPowerContextActor); ok {
		switch strings.ToLower(v) {
		case "1", "true", "yes", "on":
			cfg.PowerContextRequireActor = true
		case "0", "false", "no", "off":
			cfg.PowerContextRequireActor = false
		default:
			return nil, fmt.Errorf("%s=%q: must be a boolean (true|false|1|0)", EnvPowerContextActor, v)
		}
	}
	if v, ok := envIfNotSet(explicit, "powercontext-dir", EnvPowerContextDir); ok {
		cfg.PowerContextDir = v
	}
	if v, ok := envIfNotSet(explicit, "powercontext-python", EnvPowerContextPython); ok {
		cfg.PowerContextPython = v
	}
	if v, ok := envIfNotSet(explicit, "powercontext-socket", EnvPowerContextSocket); ok {
		cfg.PowerContextSocket = v
	}
	if v, ok := os.LookupEnv(EnvPowerContextDatabaseKind); ok {
		cfg.PowerContextDatabaseKind = v
	}
	if v, ok := os.LookupEnv(EnvPowerContextDatabaseURL); ok {
		cfg.PowerContextDatabaseURL = v
	}
	if v, ok := envIfNotSet(explicit, "mfgraph-enabled", EnvMFGraphEnabled); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: must be a boolean (true|false|1|0)", EnvMFGraphEnabled, v)
		}
		cfg.MFGraphEnabled = b
	}
	if v, ok := envIfNotSet(explicit, "mfgraph-publisher-enabled", EnvMFGraphPublisherEnabled); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: must be a boolean (true|false|1|0)", EnvMFGraphPublisherEnabled, v)
		}
		cfg.MFGraphPublisherEnabled = b
	}
	if v, ok := envIfNotSet(explicit, "mfgraph-dsn", EnvMFGraphDSN); ok {
		cfg.MFGraphDSN = v
	}
	if v, ok := envIfNotSet(explicit, "mfgraph-ops-dsn", EnvMFGraphOpsDSN); ok {
		cfg.MFGraphOpsDSN = v
	}
	if v, ok := envIfNotSet(explicit, "mfgraph-data-dir", EnvMFGraphDataDir); ok {
		cfg.MFGraphDataDir = v
	}
	if v, ok := envIfNotSet(explicit, "mfgraph-tenant-id", EnvMFGraphTenantID); ok {
		cfg.MFGraphTenantID = v
	}
	if v, ok := envIfNotSet(explicit, "mfgraph-socket", EnvMFGraphSocket); ok {
		cfg.MFGraphSocket = v
	}
	if v, ok := envIfNotSet(explicit, "mfgraph-internal-token", EnvMFGraphInternalToken); ok {
		cfg.MFGraphInternalToken = v
	}
	if v, ok := envIfNotSet(explicit, "mfgraph-publisher-interval", EnvMFGraphPublishInterval); ok {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", EnvMFGraphPublishInterval, v, err)
		}
		cfg.MFGraphPublishInterval = d
	}
	if v, ok := envIfNotSet(explicit, "mfgraph-ready-interval", EnvMFGraphReadyInterval); ok {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("%s=%q: %w", EnvMFGraphReadyInterval, v, err)
		}
		cfg.MFGraphReadyInterval = d
	}
	// The module socket defaults under the supervised-module socket dir; an
	// explicit MFGRAPH_SOCKET wins.
	if cfg.MFGraphSocket == "" {
		cfg.MFGraphSocket = filepath.Join(cfg.ModuleSocketDir, "mfgraph.sock")
	}

	return cfg, nil
}

// envIfNotSet returns the environment value unless the matching flag was set
// explicitly. An empty variable is treated as unset.
func envIfNotSet(explicit map[string]bool, flagName, envName string) (string, bool) {
	if explicit[flagName] {
		return "", false
	}
	v, ok := os.LookupEnv(envName)
	return v, ok && v != ""
}

// Validate checks the resolved configuration. main prints the error to
// stderr and exits 2.
//
// Disabled mode (mode 1) needs no database or controller: the process
// exits 0 before touching either, so only the log level and shutdown
// timeout are validated. Enabled mode requires DSNs plus the controller
// connection (dual mode).
func (c *Config) Validate() error {
	if c.Enabled {
		var missing []string
		if c.ResDSN == "" {
			missing = append(missing, EnvResDSN)
		}
		if c.OpsDSN == "" {
			missing = append(missing, EnvOpsDSN)
		}
		if len(missing) > 0 {
			return fmt.Errorf("database DSN is required: %s", strings.Join(missing, ", "))
		}
		if c.ControllerURL == "" {
			return fmt.Errorf("controller URL is required: %s", EnvControllerURL)
		}
		if c.InternalToken == "" {
			return fmt.Errorf("internal token is required: %s", EnvInternalToken)
		}
	}
	if (c.WorkDSN != "" || c.CfgDSN != "") && c.ClaimsSecret == "" {
		return fmt.Errorf("claims secret is required with a work/cfg DSN: %s", EnvClaimsSecret)
	}
	if c.SessEnabled && c.SessDSN == "" {
		return fmt.Errorf("session plane enabled but database DSN is missing: %s", EnvSessDSN)
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("invalid log level %q (want debug|info|warn|error)", c.LogLevel)
	}
	if c.ShutdownTimeout <= 0 {
		return fmt.Errorf("shutdown timeout must be positive, got %s", c.ShutdownTimeout)
	}
	if c.PowerContextProxyEnabled && !c.PowerContextEnabled {
		return fmt.Errorf("%s requires %s", EnvPowerContextProxy, EnvPowerContextEnabled)
	}
	if c.PowerContextRequireActor && !c.PowerContextProxyEnabled {
		return fmt.Errorf("%s requires %s", EnvPowerContextActor, EnvPowerContextProxy)
	}
	if c.PowerContextEnabled {
		if c.PowerContextDir == "" || c.PowerContextPython == "" || c.PowerContextSocket == "" {
			return fmt.Errorf("PowerContext requires %s, %s and %s", EnvPowerContextDir, EnvPowerContextPython, EnvPowerContextSocket)
		}
		// The module only starts in enabled mode, so the database
		// requirement is enforced there; disabled mode still exits 0
		// without touching any database.
		if c.Enabled {
			kind := strings.ToLower(strings.TrimSpace(c.PowerContextDatabaseKind))
			switch kind {
			case "":
				return fmt.Errorf("PowerContext requires %s (sqlite is not allowed)", EnvPowerContextDatabaseKind)
			case "sqlite":
				return fmt.Errorf("PowerContext %s=sqlite is not allowed in this service; use oceanbase (+ %s) or seekdb", EnvPowerContextDatabaseKind, EnvPowerContextDatabaseURL)
			case "oceanbase":
				if strings.TrimSpace(c.PowerContextDatabaseURL) == "" {
					return fmt.Errorf("PowerContext requires %s when %s=oceanbase", EnvPowerContextDatabaseURL, EnvPowerContextDatabaseKind)
				}
			case "seekdb":
				// Embedded in-process seekdb is an explicit choice. It is a
				// separate PC-local engine, not the shared D52 instance.
			default:
				return fmt.Errorf("PowerContext %s=%q: want oceanbase or seekdb", EnvPowerContextDatabaseKind, c.PowerContextDatabaseKind)
			}
		}
	}
	if c.MemoryGatewayEnabled {
		var missing []string
		if c.OpsDSN == "" {
			missing = append(missing, EnvOpsDSN)
		}
		if c.ClaimsSecret == "" {
			missing = append(missing, EnvClaimsSecret)
		}
		if len(missing) > 0 {
			return fmt.Errorf("%s requires %s", EnvMemoryGateway, strings.Join(missing, ", "))
		}
	}
	if c.MFGraphPublisherEnabled && !c.MFGraphEnabled {
		return fmt.Errorf("%s requires %s", EnvMFGraphPublisherEnabled, EnvMFGraphEnabled)
	}
	if c.MFGraphEnabled {
		var missing []string
		if c.MFGraphDSN == "" {
			missing = append(missing, EnvMFGraphDSN)
		}
		if c.MFGraphDataDir == "" {
			missing = append(missing, EnvMFGraphDataDir)
		}
		if c.MFGraphTenantID == "" {
			missing = append(missing, EnvMFGraphTenantID)
		}
		if c.MFGraphSocket == "" {
			missing = append(missing, EnvMFGraphSocket)
		}
		if c.InternalToken == "" {
			missing = append(missing, EnvInternalToken)
		}
		if c.ClaimsSecret == "" {
			missing = append(missing, EnvClaimsSecret)
		}
		if len(missing) > 0 {
			return fmt.Errorf("MFGraph module configuration is incomplete: %s", strings.Join(missing, ", "))
		}
		if !mfgraph.ValidTenantID(c.MFGraphTenantID) {
			return fmt.Errorf("%s is not a valid non-zero ULID", EnvMFGraphTenantID)
		}
		// The module's forwarder connection is the dedicated module DSN when
		// set, else the service ops DSN (the ops account then needs INSERT on
		// ops.module_outbox). Its charset must be utf8mb4-compatible, or the
		// module refuses to start (memo §2.2).
		opsDSN := c.MFGraphOpsDSN
		if opsDSN == "" {
			opsDSN = c.OpsDSN
		}
		if opsDSN != "" {
			if err := mfgraph.CheckOpsDSNCharset(opsDSN); err != nil {
				return err
			}
		}
		if c.MFGraphPublisherEnabled && c.OpsDSN == "" {
			return fmt.Errorf("%s requires %s", EnvMFGraphPublisherEnabled, EnvOpsDSN)
		}
	}
	return nil
}
