package agentconfig

import (
	"strings"
	"testing"
)

func TestRefreshManagedPromptPreservesEdits(t *testing.T) {
	for _, tc := range []struct {
		name, start, end string
		merge            func(string, string) string
	}{
		{"AGENTS", BuiltinStart, BuiltinEnd, MergeBuiltinSection},
		{"SOUL", SoulTemplateStart, SoulTemplateEnd, MergeSoulTemplate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "My instructions before\n"
			suffix := "\nAfter\n~~~md\n" + tc.start + "\nexample\n" + tc.end + "\n~~~\nlast line"
			original := prefix + tc.start + "\nold policy\n" + tc.end + suffix
			got := tc.merge(original, "new policy")
			if !strings.HasPrefix(got, prefix) || !strings.HasSuffix(got, suffix) || strings.Contains(got, "old policy") || strings.Count(got, "new policy") != 1 {
				t.Fatalf("unexpected refresh %q", got)
			}
			if again := tc.merge(got, "new policy"); again != got {
				t.Fatalf("non-idempotent refresh %q", again)
			}
			for _, bad := range []string{prefix + tc.start + "\nkeep me", prefix + tc.end, original + "\n" + tc.start + "\nkeep me"} {
				if tc.merge(bad, "new policy") != bad {
					t.Fatal("changed malformed prompt")
				}
			}
		})
	}
}
