package service

import (
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
)

func TestGovernanceSeedRuntime(t *testing.T) {
	for _, runtime := range []string{backend.RuntimeDeepSeekHarness, backend.RuntimePI} {
		if !governanceSeedRuntime(runtime) {
			t.Fatalf("governanceSeedRuntime(%q) = false, want true", runtime)
		}
	}
	for _, runtime := range []string{"", backend.RuntimeQwenPaw, backend.RuntimeHermes, backend.RuntimeOpenHuman, backend.RuntimeOpenClaw, backend.RuntimeCodex} {
		if governanceSeedRuntime(runtime) {
			t.Fatalf("governanceSeedRuntime(%q) = true, want false", runtime)
		}
	}
}
