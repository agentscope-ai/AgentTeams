package service

import (
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/config"
)

// TestWorkerEnvInjectsHarnessWorkspaceDir pins the per-agent harness root the
// TeamHarness plugin reads: the worker's HOME (agents/<name>, matching the
// runtime WorkingDir) and the manager's fixed /root/manager-workspace, not the
// team/global shared tree.
func TestWorkerEnvInjectsHarnessWorkspaceDir(t *testing.T) {
	builder := NewWorkerEnvBuilder(config.WorkerEnvDefaults{})
	worker := builder.Build("alice", &WorkerProvisionResult{})
	if got, want := worker["HOME"], "/root/agentteams-fs/agents/alice"; got != want {
		t.Fatalf("worker HOME = %q, want %q", got, want)
	}
	if got, want := worker[HarnessWorkspaceDirEnv], "/root/agentteams-fs/agents/alice"; got != want {
		t.Fatalf("worker %s = %q, want %q", HarnessWorkspaceDirEnv, got, want)
	}
	if _, ok := worker["AGENTTEAMS_WORKER_HOME"]; ok {
		t.Fatal("default worker env must not pin AGENTTEAMS_WORKER_HOME (Worker.spec.env override stays available)")
	}

	manager := builder.BuildManager("manager", &ManagerProvisionResult{}, v1beta1.ManagerSpec{})
	if got, want := manager[HarnessWorkspaceDirEnv], "/root/manager-workspace"; got != want {
		t.Fatalf("manager %s = %q, want %q", HarnessWorkspaceDirEnv, got, want)
	}
	if got, want := manager["HOME"], "/root/manager-workspace"; got != want {
		t.Fatalf("manager HOME = %q, want %q", got, want)
	}
}

// TestWorkerEnvHarnessWorkspaceBaseOverride verifies the controller-side base
// override keeps HOME, AGENTTEAMS_WORKER_HOME and the harness root aligned
// (the runtime home and the pinned harness root must not diverge), while the
// manager keeps its fixed container path.
func TestWorkerEnvHarnessWorkspaceBaseOverride(t *testing.T) {
	builder := NewWorkerEnvBuilder(config.WorkerEnvDefaults{
		HarnessWorkspaceBaseDir: "/data/harness/",
	})
	worker := builder.Build("alice", &WorkerProvisionResult{})
	for _, key := range []string{"HOME", "AGENTTEAMS_WORKER_HOME", HarnessWorkspaceDirEnv} {
		if got, want := worker[key], "/data/harness/alice"; got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}

	manager := builder.BuildManager("default", &ManagerProvisionResult{}, v1beta1.ManagerSpec{})
	if got, want := manager[HarnessWorkspaceDirEnv], ManagerWorkspaceDir; got != want {
		t.Fatalf("manager %s = %q, want %q", HarnessWorkspaceDirEnv, got, want)
	}
}

// TestWorkerSpecEnvCannotOverrideHarnessWorkspaceDir documents the override
// channel: the harness root is a system env (system-wins merge), so a
// Worker.spec.env declaration is discarded. The controller-side base
// (AGENTTEAMS_HARNESS_WORKSPACE_BASE_DIR / AGENTTEAMS_AGENT_FS_DIR) is the
// operator override.
func TestWorkerSpecEnvCannotOverrideHarnessWorkspaceDir(t *testing.T) {
	builder := NewWorkerEnvBuilder(config.WorkerEnvDefaults{})
	worker := builder.Build("alice", &WorkerProvisionResult{})
	ignored := MergeUserEnv(worker, map[string]string{
		HarnessWorkspaceDirEnv: "/evil/harness",
		"HOME":                 "/evil/home",
	})
	if got, want := worker[HarnessWorkspaceDirEnv], "/root/agentteams-fs/agents/alice"; got != want {
		t.Fatalf("%s = %q, want %q (system wins)", HarnessWorkspaceDirEnv, got, want)
	}
	if got, want := worker["HOME"], "/root/agentteams-fs/agents/alice"; got != want {
		t.Fatalf("HOME = %q, want %q (system wins)", got, want)
	}
	seen := map[string]bool{}
	for _, key := range ignored {
		seen[key] = true
	}
	if !seen[HarnessWorkspaceDirEnv] || !seen["HOME"] {
		t.Fatalf("ignored = %v, want %s and HOME discarded", ignored, HarnessWorkspaceDirEnv)
	}
}
