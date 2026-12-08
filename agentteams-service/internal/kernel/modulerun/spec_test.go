package modulerun

import (
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
)

func mfgraphManifest() *module.BundleManifest {
	return &module.BundleManifest{
		Module: "mfgraph", Version: "0.1.0",
		Runtime: &module.ModuleRuntime{
			Type:       "binary",
			Entrypoint: []string{"bin/mfgraph-server"},
			Args:       []string{"serve", "--config", "etc/module.env", "--socket", "{socket}"},
		},
		Health: &module.ModuleHealth{Path: "/healthz", Ready: "/readyz", TimeoutSeconds: 30},
	}
}

// TestBuildSpecFromManifest covers W3's spec derivation: command, {socket}
// replacement, working dir, env, health/ready paths and restart bounds.
func TestBuildSpecFromManifest(t *testing.T) {
	env := []string{"MODULE_ID=mfgraph", "MFGRAPH_DSN=mysql://u:p@tcp/db/mfgraph"}
	spec, err := BuildSpec(mfgraphManifest(), "/var/lib/modules/mfgraph/0.1.0", "/run/agentteams/modules/mfgraph.sock", env)
	if err != nil {
		t.Fatalf("spec: %v", err)
	}
	if spec.ID != "mfgraph" || spec.Version != "0.1.0" {
		t.Fatalf("identity = %q %q", spec.ID, spec.Version)
	}
	if spec.Dir != "/var/lib/modules/mfgraph/0.1.0" {
		t.Fatalf("dir = %q", spec.Dir)
	}
	wantCmd := []string{"bin/mfgraph-server", "serve", "--config", "etc/module.env", "--socket", "/run/agentteams/modules/mfgraph.sock"}
	if strings.Join(spec.Command, "\x00") != strings.Join(wantCmd, "\x00") {
		t.Fatalf("command = %v", spec.Command)
	}
	if strings.Join(spec.Env, ",") != strings.Join(env, ",") {
		t.Fatalf("env = %v", spec.Env)
	}
	if spec.HealthPath != "/healthz" || spec.ReadyPath != "/readyz" {
		t.Fatalf("health paths = %q %q", spec.HealthPath, spec.ReadyPath)
	}
	if spec.ReadyTimeout != 30*time.Second {
		t.Fatalf("ready timeout = %s", spec.ReadyTimeout)
	}
	if spec.StopTimeout != 8*time.Second {
		t.Fatalf("stop timeout = %s, want the 8s module shutdown budget", spec.StopTimeout)
	}
	if spec.MaxRestarts != 3 {
		t.Fatalf("max restarts = %d", spec.MaxRestarts)
	}
}

func TestBuildSpecDefaults(t *testing.T) {
	man := mfgraphManifest()
	man.Health = nil
	spec, err := BuildSpec(man, "/m", "/tmp/m.sock", nil)
	if err != nil {
		t.Fatal(err)
	}
	if spec.HealthPath != "/healthz" || spec.ReadyPath != "/readyz" || spec.ReadyTimeout != DefaultReadyTimeout {
		t.Fatalf("defaults = %+v", spec)
	}
}

func TestBuildSpecRejectsBadManifests(t *testing.T) {
	dir, socket := "/m", "/tmp/m.sock"
	if _, err := BuildSpec(nil, dir, socket, nil); err == nil {
		t.Fatal("nil manifest accepted")
	}
	man := mfgraphManifest()
	man.Runtime = nil
	if _, err := BuildSpec(man, dir, socket, nil); err == nil {
		t.Fatal("missing runtime accepted")
	}
	man = mfgraphManifest()
	man.Runtime.Type = "python-venv"
	if _, err := BuildSpec(man, dir, socket, nil); err == nil {
		t.Fatal("non-binary runtime accepted")
	}
	man = mfgraphManifest()
	man.Runtime.Args = []string{"serve"}
	if _, err := BuildSpec(man, dir, socket, []string{"MODULE_ID=mfgraph"}); err == nil {
		t.Fatal("command without socket placeholder or MODULE_SOCKET accepted")
	}
	// MODULE_SOCKET in env is an equivalent way to hand the socket over.
	if _, err := BuildSpec(man, dir, socket, []string{"MODULE_SOCKET=" + socket}); err != nil {
		t.Fatalf("MODULE_SOCKET env rejected: %v", err)
	}
}
