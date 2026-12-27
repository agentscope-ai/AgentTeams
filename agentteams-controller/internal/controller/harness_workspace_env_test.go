package controller

import (
	"context"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/config"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

// TestHarnessWorkspaceEnvFollowsActualHome verifies the reconciler re-aligns
// the pinned harness root with the worker's actual home: the documented
// Worker.spec.env AGENTTEAMS_WORKER_HOME override (available with the default
// base) moves the runtime home, so the TeamHarness workspace root follows it
// instead of pointing at the default agents/<name> directory.
func TestHarnessWorkspaceEnvFollowsActualHome(t *testing.T) {
	w := &v1.Worker{}
	w.Name = "alice"
	w.Namespace = "default"
	w.Spec.Runtime = "qwenpaw"
	w.Spec.Env = map[string]string{"AGENTTEAMS_WORKER_HOME": "/custom/home"}

	r := &WorkerReconciler{}
	d := MemberDeps{EnvBuilder: service.NewWorkerEnvBuilder(config.WorkerEnvDefaults{})}
	env, err := buildMemberWorkerEnv(context.Background(), d, r.workerMemberContext(w), &service.WorkerProvisionResult{})
	if err != nil {
		t.Fatalf("buildMemberWorkerEnv: %v", err)
	}
	if got, want := env[service.HarnessWorkspaceDirEnv], "/custom/home"; got != want {
		t.Fatalf("%s = %q, want %q (follows the actual worker home)", service.HarnessWorkspaceDirEnv, got, want)
	}
}

// TestHarnessWorkspaceEnvDefaultAndBaseOverride locks the two controller
// injection modes: the default root matches HOME, and an operator base
// override moves HOME, AGENTTEAMS_WORKER_HOME and the harness root together
// (Worker.spec.env cannot override the system-injected keys).
func TestHarnessWorkspaceEnvDefaultAndBaseOverride(t *testing.T) {
	cases := []struct {
		name      string
		defaults  config.WorkerEnvDefaults
		specEnv   map[string]string
		wantEnv   string
		wantHome  string
		wantWorkH string
	}{
		{
			name:     "default",
			defaults: config.WorkerEnvDefaults{},
			specEnv:  map[string]string{},
			wantEnv:  "/root/agentteams-fs/agents/alice",
			wantHome: "/root/agentteams-fs/agents/alice",
		},
		{
			name:      "base_override",
			defaults:  config.WorkerEnvDefaults{HarnessWorkspaceBaseDir: "/data/harness"},
			specEnv:   map[string]string{"AGENTTEAMS_HARNESS_WORKSPACE_DIR": "/evil", "AGENTTEAMS_WORKER_HOME": "/evil", "HOME": "/evil"},
			wantEnv:   "/data/harness/alice",
			wantHome:  "/data/harness/alice",
			wantWorkH: "/data/harness/alice",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := &v1.Worker{}
			w.Name = "alice"
			w.Namespace = "default"
			w.Spec.Runtime = "qwenpaw"
			w.Spec.Env = tc.specEnv

			r := &WorkerReconciler{}
			d := MemberDeps{EnvBuilder: service.NewWorkerEnvBuilder(tc.defaults)}
			env, err := buildMemberWorkerEnv(context.Background(), d, r.workerMemberContext(w), &service.WorkerProvisionResult{})
			if err != nil {
				t.Fatalf("buildMemberWorkerEnv: %v", err)
			}
			if got := env[service.HarnessWorkspaceDirEnv]; got != tc.wantEnv {
				t.Fatalf("%s = %q, want %q", service.HarnessWorkspaceDirEnv, got, tc.wantEnv)
			}
			if got := env["HOME"]; got != tc.wantHome {
				t.Fatalf("HOME = %q, want %q", got, tc.wantHome)
			}
			if tc.wantWorkH != "" && env["AGENTTEAMS_WORKER_HOME"] != tc.wantWorkH {
				t.Fatalf("AGENTTEAMS_WORKER_HOME = %q, want %q", env["AGENTTEAMS_WORKER_HOME"], tc.wantWorkH)
			}
		})
	}
}
