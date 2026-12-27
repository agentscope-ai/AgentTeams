package service

import (
	"path/filepath"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
)

// TestAllWorkerRuntimesIncludesCatalogRuntimes pins the runtimes that the
// builtin skill catalog derives its availability matrix from. The catalog
// iterates AllWorkerRuntimes to label every template dir, so a runtime that
// is accepted by backend.ValidRuntime but missing here silently disappears
// from the skill catalog (its workers still receive the template files, but
// the catalog cannot report the availability).
func TestAllWorkerRuntimesIncludesCatalogRuntimes(t *testing.T) {
	present := map[string]bool{}
	for _, rt := range AllWorkerRuntimes {
		present[rt] = true
	}
	// RuntimePI is registered by the Pi worker runtime; its workers are seeded
	// from the pi-worker-agent template (worker prompt + worker heartbeat for
	// the FileSync governance set), so the catalog must list it too.
	if !present[backend.RuntimePI] {
		t.Fatalf("AllWorkerRuntimes is missing %q: Pi workers would be absent from the builtin skill catalog", backend.RuntimePI)
	}
	// Guard the shared generic-template runtimes that the catalog relies on.
	for _, rt := range []string{backend.RuntimeQwenPaw, backend.RuntimeDeepSeekHarness, backend.RuntimeCodex, backend.RuntimeClaudeCode} {
		if !present[rt] {
			t.Fatalf("AllWorkerRuntimes is missing %q", rt)
		}
	}
}

// TestBuiltinAgentDirRoutesFileSyncWorkerTemplates pins the template selection
// for the FileSync runtimes: DSH and Pi workers use their own worker template
// (worker prompt + worker heartbeat), while their leaders keep the shared
// team-leader template and every other runtime keeps the generic worker-agent.
func TestBuiltinAgentDirRoutesFileSyncWorkerTemplates(t *testing.T) {
	base := t.TempDir()
	workerAgentDir := filepath.Join(base, "worker-agent")

	for runtime, wantDir := range map[string]string{
		backend.RuntimeDeepSeekHarness: "deepseek-harness-worker-agent",
		backend.RuntimePI:              "pi-worker-agent",
	} {
		if got, want := BuiltinAgentDir(workerAgentDir, "worker", runtime), filepath.Join(base, wantDir); got != want {
			t.Errorf("BuiltinAgentDir(worker, %s) = %q, want %q", runtime, got, want)
		}
		if got, want := BuiltinAgentDir(workerAgentDir, "team_leader", runtime), filepath.Join(base, "team-leader-agent"); got != want {
			t.Errorf("BuiltinAgentDir(team_leader, %s) = %q, want %q", runtime, got, want)
		}
	}
	for _, runtime := range []string{backend.RuntimeOpenClaw, backend.RuntimeCodex, backend.RuntimeQwenPaw} {
		if got := BuiltinAgentDir(workerAgentDir, "worker", runtime); got != workerAgentDir {
			t.Errorf("BuiltinAgentDir(worker, %s) = %q, want the generic worker-agent", runtime, got)
		}
	}
}
