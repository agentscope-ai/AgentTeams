package service

import (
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
	// from the generic worker template, so the catalog must list it too.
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
