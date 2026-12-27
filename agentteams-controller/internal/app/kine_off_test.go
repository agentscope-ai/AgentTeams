package app

import (
	"context"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/config"
)

// TestKineOffInitSteps verifies the R3-2 P7 no-kine startup path: with
// AGENTTEAMS_KINE=off (mgr == nil), AGENTTEAMS_AUTH_BACKEND=service and
// the reconcile driver enabled, the init steps that used to fail with
// "not yet supported" now complete instead of erroring.
func TestKineOffInitSteps(t *testing.T) {
	cfg := &config.Config{
		KubeMode:                "embedded",
		KineEnabled:             false,
		AuthBackend:             "service",
		ServiceURL:              "http://127.0.0.1:18080",
		InternalToken:           "internal-token",
		ReconcileDriverEnabled:  true,
		ReconcilePollInterval:   60 * 1000000000, // 60s: no poll during test
		ResourceProjectorEnabled: true,
		HTTPAddr:                ":0",
	}
	a := &App{cfg: cfg, namespace: "agentteams"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for _, step := range []struct {
		name string
		fn   func(context.Context) error
	}{
		{"backends", a.initBackends},
		{"service-layer", a.initServiceLayer},
		{"reconcilers", a.initReconcilers},
		{"http-server", a.initHTTPServer},
	} {
		if err := step.fn(ctx); err != nil {
			t.Fatalf("KINE=off %s failed: %v", step.name, err)
		}
	}
}

// TestKineOffDriverDisabledFailsClosed verifies that KINE=off without
// the reconcile driver still fails fast (no silent reconcile gap).
func TestKineOffDriverDisabledFailsClosed(t *testing.T) {
	cfg := &config.Config{
		KubeMode:               "embedded",
		KineEnabled:            false,
		AuthBackend:            "service",
		ServiceURL:             "http://127.0.0.1:18080",
		InternalToken:          "internal-token",
		ReconcileDriverEnabled: false,
	}
	a := &App{cfg: cfg, namespace: "agentteams"}
	if err := a.initReconcilers(context.Background()); err == nil {
		t.Fatal("KINE=off without driver should fail initReconcilers")
	}
}
