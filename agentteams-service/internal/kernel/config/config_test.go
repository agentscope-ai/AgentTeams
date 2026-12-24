package config

import (
	"strings"
	"testing"
	"time"
)

// clearServiceEnv blanks every AGENTTEAMS_SERVICE_* variable so tests do not
// depend on the ambient environment (empty values are treated as unset).
func clearServiceEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		EnvListenAddr, EnvUDS, EnvEnabled, EnvServiceID, EnvResDSN, EnvOpsDSN,
		EnvControllerURL, EnvInternalToken, EnvDefaultWorkerRuntime, EnvDefaultModel,
		EnvOutboxInterval, EnvLogLevel, EnvShutdownTimeout,
		EnvReadThrough,
		EnvPowerContextEnabled, EnvPowerContextProxy, EnvPowerContextActor, EnvPowerContextDir, EnvPowerContextPython, EnvPowerContextSocket,
		EnvPowerContextDatabaseKind, EnvPowerContextDatabaseURL,
		EnvMemoryGateway,
		EnvMFGraphEnabled, EnvMFGraphPublisherEnabled, EnvMFGraphDSN, EnvMFGraphOpsDSN, EnvMFGraphDataDir,
		EnvMFGraphTenantID, EnvMFGraphSocket, EnvMFGraphInternalToken, EnvMFGraphPublishInterval, EnvMFGraphReadyInterval,
		EnvTaskForgeSupervised, EnvTaskForgeBin, EnvModuleSocketDir,
		EnvSessEnabled, EnvSessDSN,
	} {
		t.Setenv(k, "")
	}
}

func TestLoadDefaults(t *testing.T) {
	clearServiceEnv(t)

	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("Load(nil) error: %v", err)
	}
	if cfg.ListenAddr != DefaultListenAddr {
		t.Errorf("ListenAddr = %q, want %q", cfg.ListenAddr, DefaultListenAddr)
	}
	if cfg.LogLevel != DefaultLogLevel {
		t.Errorf("LogLevel = %q, want %q", cfg.LogLevel, DefaultLogLevel)
	}
	if cfg.ShutdownTimeout != DefaultShutdownTimeout {
		t.Errorf("ShutdownTimeout = %v, want %v", cfg.ShutdownTimeout, DefaultShutdownTimeout)
	}
	if cfg.UDS != "" {
		t.Errorf("UDS = %q, want empty (disabled)", cfg.UDS)
	}
	if cfg.ReadThrough {
		t.Error("ReadThrough = true, want false by default (reads are DB-only; the flag is a dormant escape hatch)")
	}
	if cfg.ResDSN != "" || cfg.OpsDSN != "" {
		t.Errorf("DSNs must have no default, got res=%q ops=%q", cfg.ResDSN, cfg.OpsDSN)
	}
	if !cfg.PowerContextEnabled || !cfg.PowerContextProxyEnabled {
		t.Error("PowerContext must be the default memory module (D8): enabled and proxy on")
	}
	if cfg.PowerContextDir != DefaultPowerContextDir || cfg.PowerContextPython != DefaultPowerContextPython ||
		cfg.PowerContextSocket != DefaultPowerContextSocket {
		t.Errorf("PowerContext defaults = %q/%q/%q", cfg.PowerContextDir, cfg.PowerContextPython, cfg.PowerContextSocket)
	}
}

func TestLoadPowerContextConfig(t *testing.T) {
	clearServiceEnv(t)
	t.Setenv(EnvPowerContextEnabled, "true")
	t.Setenv(EnvPowerContextDir, "/opt/agentteams/powercontext")
	t.Setenv(EnvPowerContextPython, "/opt/agentteams/powercontext/venv/bin/python")
	t.Setenv(EnvPowerContextSocket, "/run/agentteams/modules/powercontext/powercontext.sock")
	t.Setenv(EnvPowerContextDatabaseKind, "oceanbase")
	t.Setenv(EnvPowerContextDatabaseURL, "mysql+aoceanbase://root@agentteams-seekdb:2881/mem?charset=utf8mb4")
	cfg, err := Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.PowerContextEnabled || cfg.PowerContextDir != "/opt/agentteams/powercontext" {
		t.Fatalf("powercontext config = %+v", cfg)
	}
	if cfg.PowerContextDatabaseKind != "oceanbase" || cfg.PowerContextDatabaseURL == "" {
		t.Fatalf("powercontext database env not loaded: kind=%q url=%q", cfg.PowerContextDatabaseKind, cfg.PowerContextDatabaseURL)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	t.Setenv(EnvPowerContextEnabled, "true")
	t.Setenv(EnvPowerContextProxy, "false")
	t.Setenv(EnvPowerContextActor, "true")
	cfg, err = Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("require-actor without proxy accepted")
	}
	t.Setenv(EnvPowerContextEnabled, "false")
	t.Setenv(EnvPowerContextProxy, "true")
	t.Setenv(EnvPowerContextActor, "false")
	cfg, err = Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("PowerContext proxy without module accepted")
	}
	t.Setenv(EnvPowerContextActor, "")
	t.Setenv(EnvPowerContextProxy, "")
	t.Setenv(EnvPowerContextEnabled, "true")
	cfg, err = Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.PowerContextPython = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("PowerContext without python accepted")
	}
}

func TestLoadEnvOverride(t *testing.T) {
	clearServiceEnv(t)
	t.Setenv(EnvPowerContextEnabled, "false")
	t.Setenv(EnvPowerContextProxy, "false")
	t.Setenv(EnvListenAddr, ":9090")
	t.Setenv(EnvUDS, "/tmp/ats.sock")
	t.Setenv(EnvResDSN, "u:p@tcp(127.0.0.1:3306)/res")
	t.Setenv(EnvOpsDSN, "u:p@tcp(127.0.0.1:3306)/ops")
	t.Setenv(EnvControllerURL, "http://127.0.0.1:8090")
	t.Setenv(EnvInternalToken, "tok")
	t.Setenv(EnvLogLevel, "debug")
	t.Setenv(EnvShutdownTimeout, "30s")
	t.Setenv(EnvReadThrough, "true")

	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	if cfg.ListenAddr != ":9090" {
		t.Errorf("ListenAddr = %q, want :9090", cfg.ListenAddr)
	}
	if cfg.UDS != "/tmp/ats.sock" {
		t.Errorf("UDS = %q, want /tmp/ats.sock", cfg.UDS)
	}
	if cfg.ResDSN != "u:p@tcp(127.0.0.1:3306)/res" {
		t.Errorf("ResDSN = %q", cfg.ResDSN)
	}
	if cfg.OpsDSN != "u:p@tcp(127.0.0.1:3306)/ops" {
		t.Errorf("OpsDSN = %q", cfg.OpsDSN)
	}
	if cfg.ControllerURL != "http://127.0.0.1:8090" {
		t.Errorf("ControllerURL = %q", cfg.ControllerURL)
	}
	if cfg.InternalToken != "tok" {
		t.Errorf("InternalToken = %q", cfg.InternalToken)
	}
	if cfg.LogLevel != "debug" {
		t.Errorf("LogLevel = %q, want debug", cfg.LogLevel)
	}
	if cfg.ShutdownTimeout != 30*time.Second {
		t.Errorf("ShutdownTimeout = %v, want 30s", cfg.ShutdownTimeout)
	}
	if !cfg.ReadThrough {
		t.Error("ReadThrough = false, want env override true (opt-in escape hatch)")
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate with both DSNs set: %v", err)
	}
}

func TestLoadMemoryGatewayConfig(t *testing.T) {
	clearServiceEnv(t)
	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	if cfg.MemoryGatewayEnabled {
		t.Fatal("MemoryGatewayEnabled must default to false")
	}

	t.Setenv(EnvMemoryGateway, "true")
	t.Setenv(EnvOpsDSN, "u:p@tcp(127.0.0.1:3306)/ops")
	t.Setenv(EnvClaimsSecret, "claims-secret")
	t.Setenv(EnvPowerContextDatabaseKind, "oceanbase")
	t.Setenv(EnvPowerContextDatabaseURL, "mysql+aoceanbase://root@db:2881/mem?charset=utf8mb4")
	cfg, err = Load(nil)
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	if !cfg.MemoryGatewayEnabled {
		t.Fatal("MemoryGatewayEnabled = false, want env true")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate with ops DSN and claims secret: %v", err)
	}
}

func TestMemoryGatewayRequiresOpsDSNAndClaimsSecret(t *testing.T) {
	clearServiceEnv(t)
	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	cfg.MemoryGatewayEnabled = true
	cfg.LogLevel = DefaultLogLevel
	cfg.ShutdownTimeout = DefaultShutdownTimeout
	// Isolate the memory gateway requirement from the default-enabled PC
	// module (tested separately).
	cfg.PowerContextEnabled = false
	cfg.PowerContextProxyEnabled = false

	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate memory gateway without ops DSN or claims secret: want error, got nil")
	} else if !strings.Contains(err.Error(), EnvOpsDSN) || !strings.Contains(err.Error(), EnvClaimsSecret) {
		t.Errorf("error %q must name %s and %s", err.Error(), EnvOpsDSN, EnvClaimsSecret)
	}

	cfg.OpsDSN = "u:p@tcp(127.0.0.1:3306)/ops"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), EnvClaimsSecret) {
		t.Errorf("memory gateway without claims secret: want error naming %s, got %v", EnvClaimsSecret, err)
	}

	cfg.OpsDSN = ""
	cfg.ClaimsSecret = "claims-secret"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), EnvOpsDSN) {
		t.Errorf("memory gateway without ops DSN: want error naming %s, got %v", EnvOpsDSN, err)
	}
}

func TestLoadMemoryGatewayBadBoolean(t *testing.T) {
	clearServiceEnv(t)
	t.Setenv(EnvMemoryGateway, "maybe")
	if _, err := Load(nil); err == nil || !strings.Contains(err.Error(), EnvMemoryGateway) {
		t.Fatalf("Load with bad %s: want error naming it, got %v", EnvMemoryGateway, err)
	}
}

func TestLoadFlagBeatsEnv(t *testing.T) {
	clearServiceEnv(t)
	t.Setenv(EnvListenAddr, ":9090")
	t.Setenv(EnvResDSN, "env-res-dsn")
	t.Setenv(EnvReadThrough, "true")

	cfg, err := Load([]string{"-listen-addr", ":7070", "-res-dsn", "flag-res-dsn", "-read-through=false"})
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	if cfg.ListenAddr != ":7070" {
		t.Errorf("ListenAddr = %q, want :7070 (flag beats env)", cfg.ListenAddr)
	}
	if cfg.ResDSN != "flag-res-dsn" {
		t.Errorf("ResDSN = %q, want flag-res-dsn (flag beats env)", cfg.ResDSN)
	}
	if cfg.OpsDSN != "" {
		t.Errorf("OpsDSN = %q, want empty", cfg.OpsDSN)
	}
	if cfg.ReadThrough {
		t.Error("ReadThrough = true, want flag false to beat env true")
	}
}

func TestLoadBadShutdownTimeout(t *testing.T) {
	clearServiceEnv(t)
	t.Setenv(EnvShutdownTimeout, "not-a-duration")
	if _, err := Load(nil); err == nil {
		t.Fatal("Load with invalid AGENTTEAMS_SERVICE_SHUTDOWN_TIMEOUT: want error, got nil")
	}
}

func TestValidateDisabledNeedsNothing(t *testing.T) {
	clearServiceEnv(t)
	t.Setenv(EnvPowerContextEnabled, "false")
	t.Setenv(EnvPowerContextProxy, "false")

	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	if cfg.Enabled {
		t.Fatal("Enabled must default to false (G1 mode 1)")
	}
	// Disabled mode (mode 1): no DSNs, no controller — Validate passes.
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate disabled with no DSNs: %v", err)
	}
	if cfg.ServiceID != DefaultServiceID {
		t.Errorf("ServiceID = %q, want %q", cfg.ServiceID, DefaultServiceID)
	}
	if cfg.DefaultWorkerRuntime != DefaultWorkerRuntime {
		t.Errorf("DefaultWorkerRuntime = %q, want %q", cfg.DefaultWorkerRuntime, DefaultWorkerRuntime)
	}
	if cfg.OutboxInterval != DefaultOutboxInterval {
		t.Errorf("OutboxInterval = %v, want %v", cfg.OutboxInterval, DefaultOutboxInterval)
	}
}

func TestValidateEnabledRequiresEverything(t *testing.T) {
	clearServiceEnv(t)

	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	cfg.Enabled = true
	cfg.LogLevel = DefaultLogLevel
	cfg.ShutdownTimeout = DefaultShutdownTimeout
	// Isolate the DSN contract from the default-enabled PC module.
	cfg.PowerContextEnabled = false
	cfg.PowerContextProxyEnabled = false

	err = cfg.Validate()
	if err == nil {
		t.Fatal("Validate enabled with no DSNs: want error, got nil")
	}
	if !strings.Contains(err.Error(), "database DSN is required") {
		t.Errorf("error %q must contain %q", err.Error(), "database DSN is required")
	}
	if !strings.Contains(err.Error(), EnvResDSN) || !strings.Contains(err.Error(), EnvOpsDSN) {
		t.Errorf("error %q must name both missing env vars", err.Error())
	}

	cfg.ResDSN = "u:p@tcp(h)/res"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), EnvOpsDSN) {
		t.Errorf("only ResDSN set: want error naming %s, got %v", EnvOpsDSN, err)
	}

	cfg = &Config{}
	cfg.Enabled = true
	cfg.OpsDSN = "u:p@tcp(h)/ops"
	cfg.LogLevel = DefaultLogLevel
	cfg.ShutdownTimeout = DefaultShutdownTimeout
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), EnvResDSN) {
		t.Errorf("only OpsDSN set: want error naming %s, got %v", EnvResDSN, err)
	}

	cfg.ResDSN = "u:p@tcp(h)/res"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), EnvControllerURL) {
		t.Errorf("DSNs set, no controller: want error naming %s, got %v", EnvControllerURL, err)
	}
	cfg.ControllerURL = "http://c"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), EnvInternalToken) {
		t.Errorf("no token: want error naming %s, got %v", EnvInternalToken, err)
	}
	cfg.InternalToken = "t"
	if err := cfg.Validate(); err != nil {
		t.Errorf("enabled with everything set: %v", err)
	}
}

func TestLoadEnabledEnv(t *testing.T) {
	clearServiceEnv(t)
	t.Setenv(EnvEnabled, "true")
	t.Setenv(EnvServiceID, "svc-1")
	t.Setenv(EnvDefaultWorkerRuntime, "qwenpaw")
	t.Setenv(EnvDefaultModel, "model-x")
	t.Setenv(EnvOutboxInterval, "250ms")

	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	if !cfg.Enabled {
		t.Error("Enabled = false, want true")
	}
	if cfg.ServiceID != "svc-1" {
		t.Errorf("ServiceID = %q, want svc-1", cfg.ServiceID)
	}
	if cfg.DefaultWorkerRuntime != "qwenpaw" {
		t.Errorf("DefaultWorkerRuntime = %q, want qwenpaw", cfg.DefaultWorkerRuntime)
	}
	if cfg.DefaultModel != "model-x" {
		t.Errorf("DefaultModel = %q, want model-x", cfg.DefaultModel)
	}
	if cfg.OutboxInterval != 250*time.Millisecond {
		t.Errorf("OutboxInterval = %v, want 250ms", cfg.OutboxInterval)
	}

	clearServiceEnv(t)
	t.Setenv(EnvEnabled, "banana")
	if _, err := Load(nil); err == nil {
		t.Error("invalid ENABLED value: want error, got nil")
	}
}

func TestValidateBadLogLevel(t *testing.T) {
	cfg := &Config{
		ResDSN:          "u:p@tcp(h)/res",
		OpsDSN:          "u:p@tcp(h)/ops",
		LogLevel:        "verbose",
		ShutdownTimeout: DefaultShutdownTimeout,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate with LogLevel=verbose: want error, got nil")
	}
}

func TestValidateNonPositiveTimeout(t *testing.T) {
	cfg := &Config{
		ResDSN:   "u:p@tcp(h)/res",
		OpsDSN:   "u:p@tcp(h)/ops",
		LogLevel: DefaultLogLevel,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate with zero ShutdownTimeout: want error, got nil")
	}
}

// U5-2: the supervised task module knobs parse from env; supervised stays
// off by default so production behavior is unchanged.
func TestLoadTaskForgeEnv(t *testing.T) {
	clearServiceEnv(t)

	cfg, err := Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TaskForgeSupervised {
		t.Error("TaskForgeSupervised must default to false")
	}
	if cfg.TaskForgeBin != "taskforge" {
		t.Errorf("TaskForgeBin = %q, want taskforge (PATH lookup)", cfg.TaskForgeBin)
	}
	if cfg.ModuleSocketDir != "/run/agentteams/modules" {
		t.Errorf("ModuleSocketDir = %q, want /run/agentteams/modules", cfg.ModuleSocketDir)
	}

	t.Setenv(EnvTaskForgeSupervised, "1")
	t.Setenv(EnvTaskForgeBin, "/usr/local/bin/taskforge")
	t.Setenv(EnvModuleSocketDir, "/sock")
	cfg, err = Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.TaskForgeSupervised {
		t.Error("TaskForgeSupervised = false, want true from env")
	}
	if cfg.TaskForgeBin != "/usr/local/bin/taskforge" || cfg.ModuleSocketDir != "/sock" {
		t.Errorf("taskforge env override = %q/%q", cfg.TaskForgeBin, cfg.ModuleSocketDir)
	}

	t.Setenv(EnvTaskForgeSupervised, "0")
	cfg, err = Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TaskForgeSupervised {
		t.Error("TaskForgeSupervised = true after env 0")
	}

	t.Setenv(EnvTaskForgeSupervised, "not-a-bool")
	if _, err := Load(nil); err == nil {
		t.Fatal("Load with invalid " + EnvTaskForgeSupervised + ": want error, got nil")
	}
}

// TestPowerContextDatabaseNeverDefaultsToSQLite is the "no SQLite default"
// gate: a default-enabled PC module must refuse to start without an explicit
// PC database, and SQLite is rejected outright.
func TestPowerContextDatabaseNeverDefaultsToSQLite(t *testing.T) {
	clearServiceEnv(t)
	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	// PC validation of the database runs in enabled mode (that is the only
	// mode that starts the module).
	cfg.Enabled = true
	cfg.ResDSN = "u:p@tcp(h)/res"
	cfg.OpsDSN = "u:p@tcp(h)/ops"
	cfg.ControllerURL = "http://c"
	cfg.InternalToken = "t"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), EnvPowerContextDatabaseKind) {
		t.Fatalf("PC without database kind: want error naming %s, got %v", EnvPowerContextDatabaseKind, err)
	}

	cfg.PowerContextDatabaseKind = "sqlite"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "sqlite") {
		t.Fatalf("PC sqlite: want rejection, got %v", err)
	}

	cfg.PowerContextDatabaseKind = "oceanbase"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), EnvPowerContextDatabaseURL) {
		t.Fatalf("PC oceanbase without URL: want error naming %s, got %v", EnvPowerContextDatabaseURL, err)
	}

	cfg.PowerContextDatabaseURL = "mysql+aoceanbase://root@agentteams-seekdb:2881/mem?charset=utf8mb4"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("PC oceanbase with URL: %v", err)
	}
}

// The session plane is opt-in; enabling it without its DSN fails validation
// instead of silently dropping the schema.
func TestValidateSessEnabledRequiresDSN(t *testing.T) {
	clearServiceEnv(t)
	cfg, err := Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SessEnabled || cfg.SessDSN != "" {
		t.Fatalf("session plane must default off: %+v", cfg)
	}
	t.Setenv(EnvSessEnabled, "true")
	cfg, err = Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SessEnabled {
		t.Fatal("SessEnabled not parsed from env")
	}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), EnvSessDSN) {
		t.Fatalf("Validate without sess DSN = %v, want error naming %s", err, EnvSessDSN)
	}
	t.Setenv(EnvSessDSN, "u:p@tcp(db:3306)/sess")
	cfg, err = Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate with sess DSN: %v", err)
	}
	t.Setenv(EnvSessEnabled, "not-a-bool")
	if _, err := Load(nil); err == nil {
		t.Fatal("Load with invalid " + EnvSessEnabled + ": want error, got nil")
	}
}
