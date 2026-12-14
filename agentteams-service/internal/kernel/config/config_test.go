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
		EnvListenAddr, EnvUDS, EnvEnabled, EnvServiceID, EnvResDSN, EnvOpsDSN, EnvMemDSN,
		EnvControllerURL, EnvInternalToken, EnvDefaultWorkerRuntime, EnvDefaultModel,
		EnvOutboxInterval, EnvLogLevel, EnvShutdownTimeout,
		EnvPowerContextEnabled, EnvPowerContextProxy, EnvPowerContextActor, EnvPowerContextDir, EnvPowerContextPython, EnvPowerContextSocket,
		EnvMemoryGateway,
		EnvMFGraphEnabled, EnvMFGraphPublisherEnabled, EnvMFGraphDSN, EnvMFGraphOpsDSN, EnvMFGraphDataDir,
		EnvMFGraphTenantID, EnvMFGraphSocket, EnvMFGraphInternalToken, EnvMFGraphPublishInterval, EnvMFGraphReadyInterval,
		EnvTaskForgeSupervised, EnvTaskForgeBin, EnvModuleSocketDir,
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
	if !cfg.ReadThrough {
		t.Error("ReadThrough = false, want true by default")
	}
	if cfg.ResDSN != "" || cfg.OpsDSN != "" {
		t.Errorf("DSNs must have no default, got res=%q ops=%q", cfg.ResDSN, cfg.OpsDSN)
	}
}

func TestLoadPowerContextConfig(t *testing.T) {
	clearServiceEnv(t)
	t.Setenv(EnvPowerContextEnabled, "true")
	t.Setenv(EnvPowerContextDir, "/opt/agentteams/powercontext")
	t.Setenv(EnvPowerContextPython, "/opt/agentteams/powercontext/venv/bin/python")
	t.Setenv(EnvPowerContextSocket, "/run/agentteams/modules/powercontext/powercontext.sock")
	cfg, err := Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.PowerContextEnabled || cfg.PowerContextDir != "/opt/agentteams/powercontext" {
		t.Fatalf("powercontext config = %+v", cfg)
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
	t.Setenv(EnvPowerContextPython, "")
	cfg, err = Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("PowerContext without python accepted")
	}
}

func TestLoadEnvOverride(t *testing.T) {
	clearServiceEnv(t)
	t.Setenv(EnvListenAddr, ":9090")
	t.Setenv(EnvUDS, "/tmp/ats.sock")
	t.Setenv(EnvResDSN, "u:p@tcp(127.0.0.1:3306)/res")
	t.Setenv(EnvOpsDSN, "u:p@tcp(127.0.0.1:3306)/ops")
	t.Setenv(EnvControllerURL, "http://127.0.0.1:8090")
	t.Setenv(EnvInternalToken, "tok")
	t.Setenv(EnvLogLevel, "debug")
	t.Setenv(EnvShutdownTimeout, "30s")
	t.Setenv(EnvReadThrough, "false")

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
	if cfg.ReadThrough {
		t.Error("ReadThrough = true, want env override false")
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
	t.Setenv(EnvMemDSN, "u:p@tcp(127.0.0.1:3306)/mem")
	t.Setenv(EnvClaimsSecret, "claims-secret")
	cfg, err = Load(nil)
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	if !cfg.MemoryGatewayEnabled {
		t.Fatal("MemoryGatewayEnabled = false, want env true")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate with mem DSN and claims secret: %v", err)
	}
}

func TestMemoryGatewayRequiresMemDSNAndClaimsSecret(t *testing.T) {
	clearServiceEnv(t)
	cfg, err := Load(nil)
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	cfg.MemoryGatewayEnabled = true
	cfg.LogLevel = DefaultLogLevel
	cfg.ShutdownTimeout = DefaultShutdownTimeout

	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate memory gateway without mem DSN or claims secret: want error, got nil")
	} else if !strings.Contains(err.Error(), EnvMemDSN) || !strings.Contains(err.Error(), EnvClaimsSecret) {
		t.Errorf("error %q must name %s and %s", err.Error(), EnvMemDSN, EnvClaimsSecret)
	}

	cfg.MemDSN = "u:p@tcp(127.0.0.1:3306)/mem"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), EnvClaimsSecret) {
		t.Errorf("memory gateway without claims secret: want error naming %s, got %v", EnvClaimsSecret, err)
	}

	cfg.MemDSN = ""
	cfg.ClaimsSecret = "claims-secret"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), EnvMemDSN) {
		t.Errorf("memory gateway without mem DSN: want error naming %s, got %v", EnvMemDSN, err)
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

	cfg, err := Load([]string{"-listen-addr", ":7070", "-res-dsn", "flag-res-dsn"})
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
