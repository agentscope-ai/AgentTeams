package config

import (
	"strings"
	"testing"
	"time"
)

// TestMFGraphDefaultsOff: with no MFGraph env the switches stay off, so the
// boot path is unchanged.
func TestMFGraphDefaultsOff(t *testing.T) {
	clearServiceEnv(t)
	cfg, err := Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MFGraphEnabled || cfg.MFGraphPublisherEnabled {
		t.Fatalf("mfgraph switches default on: %+v", cfg)
	}
	if cfg.MFGraphDataDir != DefaultMFGraphDataDir || cfg.MFGraphTenantID != DefaultMFGraphTenantID {
		t.Fatalf("mfgraph defaults = %q %q", cfg.MFGraphDataDir, cfg.MFGraphTenantID)
	}
	if cfg.MFGraphPublishInterval != DefaultMFGraphPublishInterval || cfg.MFGraphReadyInterval != DefaultMFGraphReadyInterval {
		t.Fatalf("intervals = %s %s", cfg.MFGraphPublishInterval, cfg.MFGraphReadyInterval)
	}
	// The module socket follows the supervised-module socket dir.
	if want := "/run/agentteams/modules/mfgraph.sock"; cfg.MFGraphSocket != want {
		t.Fatalf("socket default = %q, want %q", cfg.MFGraphSocket, want)
	}
}

// TestMFGraphLoadEnv resolves the M1.0a deployment env.
func TestMFGraphLoadEnv(t *testing.T) {
	clearServiceEnv(t)
	t.Setenv(EnvPowerContextEnabled, "false")
	t.Setenv(EnvPowerContextProxy, "false")
	t.Setenv(EnvEnabled, "true")
	t.Setenv(EnvResDSN, "root:@tcp(db:2881)/res?parseTime=true")
	t.Setenv(EnvOpsDSN, "root:@tcp(db:2881)/ops?parseTime=true")
	t.Setenv(EnvControllerURL, "http://controller:8090")
	t.Setenv(EnvInternalToken, "internal-token")
	t.Setenv(EnvClaimsSecret, "claims-secret")
	t.Setenv(EnvMFGraphEnabled, "true")
	t.Setenv(EnvMFGraphPublisherEnabled, "true")
	t.Setenv(EnvMFGraphDSN, "root:@tcp(db:2881)/mfgraph?parseTime=true")
	t.Setenv(EnvMFGraphOpsDSN, "root:@tcp(db:2881)/ops?parseTime=true&charset=utf8mb4")
	t.Setenv(EnvMFGraphDataDir, "/srv/mfgraph")
	t.Setenv(EnvMFGraphTenantID, "01M7MT9K23WZC95EECHGDBSYH7")
	t.Setenv(EnvMFGraphSocket, "/run/agentteams/modules/mfgraph.sock")
	t.Setenv(EnvMFGraphInternalToken, "fixed-module-token")
	t.Setenv(EnvMFGraphPublishInterval, "5s")
	t.Setenv(EnvMFGraphReadyInterval, "45s")
	cfg, err := Load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.MFGraphEnabled || !cfg.MFGraphPublisherEnabled {
		t.Fatalf("switches = %v %v", cfg.MFGraphEnabled, cfg.MFGraphPublisherEnabled)
	}
	if cfg.MFGraphDSN != "root:@tcp(db:2881)/mfgraph?parseTime=true" || cfg.MFGraphDataDir != "/srv/mfgraph" {
		t.Fatalf("dsn/data = %q %q", cfg.MFGraphDSN, cfg.MFGraphDataDir)
	}
	if cfg.MFGraphSocket != "/run/agentteams/modules/mfgraph.sock" || cfg.MFGraphInternalToken != "fixed-module-token" {
		t.Fatalf("socket/token = %q %q", cfg.MFGraphSocket, cfg.MFGraphInternalToken)
	}
	if cfg.MFGraphPublishInterval != 5*time.Second || cfg.MFGraphReadyInterval != 45*time.Second {
		t.Fatalf("intervals = %s %s", cfg.MFGraphPublishInterval, cfg.MFGraphReadyInterval)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

func TestMFGraphValidate(t *testing.T) {
	base := func() *Config {
		c := &Config{
			Enabled: true, ResDSN: "res", OpsDSN: "root:@tcp(db:2881)/ops?parseTime=true",
			ControllerURL: "http://c", InternalToken: "t",
			ClaimsSecret: "s", LogLevel: "info", ShutdownTimeout: 15 * time.Second,
			MFGraphEnabled: true, MFGraphDSN: "dsn", MFGraphDataDir: "/data/mfgraph",
			MFGraphTenantID: DefaultMFGraphTenantID, MFGraphSocket: "/run/mfgraph.sock",
		}
		return c
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("valid: %v", err)
	}
	c := base()
	c.MFGraphEnabled = false
	c.MFGraphPublisherEnabled = true
	if err := c.Validate(); err == nil {
		t.Fatal("publisher without enabled accepted")
	}
	c = base()
	c.MFGraphPublisherEnabled = true
	if err := c.Validate(); err != nil {
		t.Fatalf("publisher with enabled+ops: %v", err)
	}
	c = base()
	c.OpsDSN = ""
	c.MFGraphPublisherEnabled = true
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), EnvOpsDSN) {
		t.Fatalf("publisher without ops dsn error = %v", err)
	}
	c = base()
	c.MFGraphDSN = ""
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), EnvMFGraphDSN) {
		t.Fatalf("missing dsn error = %v", err)
	}
	c = base()
	c.MFGraphTenantID = "00000000000000000000000000"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), EnvMFGraphTenantID) {
		t.Fatalf("zero tenant error = %v", err)
	}
	c = base()
	c.MFGraphOpsDSN = "root:@tcp(db:2881)/ops?charset=latin1"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "utf8mb4") {
		t.Fatalf("bad ops charset error = %v", err)
	}
	c = base()
	c.ClaimsSecret = ""
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), EnvClaimsSecret) {
		t.Fatalf("missing claims secret error = %v", err)
	}
}
