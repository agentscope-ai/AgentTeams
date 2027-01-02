package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/config"
)

// disabled mode (default) boots nothing and exits 0.
func TestRunDisabledExitsZero(t *testing.T) {
	t.Setenv(config.EnvEnabled, "false")
	t.Setenv(config.EnvResDSN, "")
	t.Setenv(config.EnvOpsDSN, "")
	if code := run(nil); code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
}

// Enabled without DSNs: config error → exit 2 with the frozen message
// (config.Validate).
func TestRunEnabledMissingDSN(t *testing.T) {
	t.Setenv(config.EnvEnabled, "")
	t.Setenv(config.EnvResDSN, "")
	t.Setenv(config.EnvOpsDSN, "")
	if code := run([]string{"--enabled=true"}); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
}

// A config flag parse error is also exit 2.
func TestRunBadFlag(t *testing.T) {
	if code := run([]string{"--no-such-flag"}); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
}

// U5-2: the supervised task module contract carries exactly the env the
// module binary reads (per-boot token, socket, DSNs, log level, protocol
// switch) and the configured binary as the command.
func TestTaskForgeModuleSpecEnv(t *testing.T) {
	spec := taskforgeModuleSpec("taskforge", "/sock", "tok-1", "info",
		"w:pw@tcp(127.0.0.1:3306)/work?parseTime=true", "o:pw@tcp(127.0.0.1:3306)/ops", "c:pw@tcp(127.0.0.1:3306)/cfg", "r:pw@tcp(127.0.0.1:3306)/res", true)

	if spec.ID != "taskforge" {
		t.Fatalf("spec.ID = %q, want taskforge", spec.ID)
	}
	if spec.SocketPath != "/sock/taskforge.sock" {
		t.Errorf("spec.SocketPath = %q, want /sock/taskforge.sock", spec.SocketPath)
	}
	if len(spec.Command) != 1 || spec.Command[0] != "taskforge" {
		t.Fatalf("spec.Command = %v, want [taskforge]", spec.Command)
	}
	if spec.ReadyTimeout != time.Minute || spec.MaxRestarts != 3 {
		t.Errorf("supervisor knobs = %v/%d, want 1m/3", spec.ReadyTimeout, spec.MaxRestarts)
	}

	env := map[string]string{}
	for _, kv := range spec.Env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", kv)
		}
		env[k] = v
	}
	want := map[string]string{
		"MODULE_ID":                  "taskforge",
		"MODULE_SOCKET":              "/sock/taskforge.sock",
		"MODULE_INTERNAL_TOKEN":      "tok-1",
		"TASKFORGE_WORK_DSN":         "w:pw@tcp(127.0.0.1:3306)/work?parseTime=true",
		"TASKFORGE_OPS_DSN":          "o:pw@tcp(127.0.0.1:3306)/ops",
		"TASKFORGE_CFG_DSN":          "c:pw@tcp(127.0.0.1:3306)/cfg",
		"TASKFORGE_RES_DSN":          "r:pw@tcp(127.0.0.1:3306)/res",
		"TASKFORGE_LOG_LEVEL":        "info",
		"TASKFORGE_PROTOCOL_ENFORCE": "true",
	}
	if len(env) != len(want) {
		t.Fatalf("spec env = %v, want exactly %d keys", env, len(want))
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("env %s = %q, want %q", k, env[k], v)
		}
	}

	// Default binary name (PATH lookup) and protocol enforcement off.
	spec2 := taskforgeModuleSpec("taskforge", "/run/agentteams/modules", "t", "debug", "", "", "", "", false)
	if len(spec2.Command) != 1 || spec2.Command[0] != "taskforge" {
		t.Fatalf("default command = %v", spec2.Command)
	}
	if spec2.SocketPath != filepath.Join("/run/agentteams/modules", "taskforge.sock") {
		t.Errorf("default socket = %q", spec2.SocketPath)
	}
	env2 := map[string]string{}
	for _, kv := range spec2.Env {
		k, v, _ := strings.Cut(kv, "=")
		env2[k] = v
	}
	if env2["TASKFORGE_PROTOCOL_ENFORCE"] != "false" {
		t.Errorf("TASKFORGE_PROTOCOL_ENFORCE = %q, want false", env2["TASKFORGE_PROTOCOL_ENFORCE"])
	}
	if env2["TASKFORGE_WORK_DSN"] != "" || env2["TASKFORGE_OPS_DSN"] != "" || env2["TASKFORGE_CFG_DSN"] != "" {
		t.Errorf("empty DSNs must pass through as empty: %v", env2)
	}
}
