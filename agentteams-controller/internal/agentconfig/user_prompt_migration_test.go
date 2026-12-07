package agentconfig

import (
	"errors"
	"strings"
	"testing"
)

func TestMergeLegacyUserPrompt(t *testing.T) {
	merged, err := MergeLegacyUserPrompt(LegacyPromptFiles{
		Identity: "I am the backend engineer.",
		Soul:     SoulTemplateStart + "\nmanaged role\n" + SoulTemplateEnd + "\nBe concise.",
		Agents:   "Before\n" + BuiltinStart + "\nmanaged policy\n" + BuiltinEnd + "\nAfter\n<!-- agentteams-team-context-start -->\nmanaged roster\n<!-- agentteams-team-context-end -->",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, wanted := range []string{"I am the backend engineer.", "Be concise.", "Before", "After"} {
		if !strings.Contains(merged, wanted) {
			t.Errorf("missing user text %q: %s", wanted, merged)
		}
	}
	if strings.Contains(merged, "managed ") || strings.Contains(merged, "agentteams-") {
		t.Fatalf("generated text leaked into user prompt: %s", merged)
	}
}

func TestMergeLegacyUserPromptRejectsAmbiguousMigration(t *testing.T) {
	for _, content := range []string{
		BuiltinStart + "\nuser text",
		BuiltinEnd,
		BuiltinStart + "\n" + SoulTemplateStart + "\n" + BuiltinEnd,
	} {
		if _, err := MergeLegacyUserPrompt(LegacyPromptFiles{Agents: content}); !errors.Is(err, ErrInvalidUserPrompt) {
			t.Errorf("ambiguous structure must fail without writing: %q: %v", content, err)
		}
	}
}
