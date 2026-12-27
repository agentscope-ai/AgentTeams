package service

import (
	"path/filepath"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
)

// AllWorkerRuntimes is the full set of supported worker runtimes (mirrors
// the backend.Runtime* constants). The skill catalog uses it to derive the
// template→runtime mapping from BuiltinAgentDir.
var AllWorkerRuntimes = []string{
	backend.RuntimeOpenClaw,
	backend.RuntimeCopaw,
	backend.RuntimeHermes,
	backend.RuntimeOpenHuman,
	backend.RuntimeQwenPaw,
	backend.RuntimeDeepSeekHarness,
	backend.RuntimeCodex,
	backend.RuntimeQwenChatGPT, backend.RuntimeDSHChatGPT, backend.RuntimeQoderSubscription, backend.RuntimeChatGPT,
	backend.RuntimeAntigravity,
	backend.RuntimeOpenCode,
	backend.RuntimeClaudeCode,
	backend.RuntimePI,
}

// BuiltinAgentDir returns the agent template directory that seeds the given
// (role, runtime) pair. It is the single source of truth for template
// selection: the Deployer seeds SOUL.md / AGENTS.md / builtin skills from
// this directory, and the read-only skill catalog derives its
// template→runtime availability mapping from the same function, so the two
// can never drift apart.
func BuiltinAgentDir(workerAgentDir, role, runtime string) string {
	baseDir := filepath.Dir(workerAgentDir)
	switch role {
	case "manager":
		return filepath.Join(baseDir, "manager-agent")
	case "team_leader":
		return filepath.Join(baseDir, "team-leader-agent")
	default:
		switch runtime {
		case backend.RuntimeCopaw:
			return filepath.Join(baseDir, "copaw-worker-agent")
		case backend.RuntimeHermes:
			return filepath.Join(baseDir, "hermes-worker-agent")
		case backend.RuntimeDeepSeekHarness:
			// FileSync runtimes pull SOUL.md / AGENTS.md / HEARTBEAT.md from
			// storage (T-54 C3). Their worker templates carry the shared worker
			// prompt plus a worker heartbeat, without changing the generic
			// worker-agent used by OpenClaw and the subscription Harnesses.
			return filepath.Join(baseDir, "deepseek-harness-worker-agent")
		case backend.RuntimePI:
			return filepath.Join(baseDir, "pi-worker-agent")
		}
		return workerAgentDir
	}
}
