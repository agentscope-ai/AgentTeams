package agentconfig

import (
	"fmt"
	"strings"
)

// LegacyPromptFiles is a snapshot of the three legacy workspace files.
// Callers must resolve legacy inline CR values and workspace conflicts before
// invoking the migration; this function never reads or updates a CR.
type LegacyPromptFiles struct {
	Identity string
	Soul     string
	Agents   string
}

// MergeLegacyUserPrompt builds the initial single-file prompt. It retains
// user-authored text outside known generated sections. The generated content
// is supplied separately by Harness/TeamHarness after the cutover.
// It must only be used during migration, never during normal reconcile.
func MergeLegacyUserPrompt(files LegacyPromptFiles) (string, error) {
	parts := []struct{ title, content string }{
		{"Identity", files.Identity},
		{"Persona and business context", files.Soul},
		{"Work instructions", files.Agents},
	}
	seen := map[string]bool{}
	var result []string
	for _, part := range parts {
		if err := validateUserPrompt(part.content); err != nil {
			return "", err
		}
		text, err := removeGeneratedPromptSections(part.content)
		if err != nil {
			return "", err
		}
		text = strings.TrimSpace(text)
		if text == "" || seen[text] {
			continue
		}
		seen[text] = true
		result = append(result, "## "+part.title+"\n\n"+text)
	}
	if len(result) == 0 {
		return "", nil
	}
	merged := strings.Join(result, "\n\n") + "\n"
	return merged, validateUserPrompt(merged)
}

func removeGeneratedPromptSections(content string) (string, error) {
	pairs := map[string]string{
		BuiltinStart:                             BuiltinEnd,
		SoulTemplateStart:                        SoulTemplateEnd,
		"<!-- agentteams-team-context-start -->": "<!-- agentteams-team-context-end -->",
		"<!-- agentteams-manager-role-start -->": "<!-- agentteams-manager-role-end -->",
	}
	ends := map[string]bool{}
	for _, end := range pairs {
		ends[end] = true
	}
	var expected string
	var kept []string
	for _, line := range strings.Split(content, "\n") {
		marker := strings.TrimSpace(line)
		if end, ok := pairs[marker]; ok {
			if expected != "" {
				return "", fmt.Errorf("%w: nested generated prompt section; manual migration required", ErrInvalidUserPrompt)
			}
			expected = end
			continue
		}
		if ends[marker] {
			if expected != marker {
				return "", fmt.Errorf("%w: unmatched generated prompt section; manual migration required", ErrInvalidUserPrompt)
			}
			expected = ""
			continue
		}
		if expected == "" {
			kept = append(kept, line)
		}
	}
	if expected != "" {
		return "", fmt.Errorf("%w: unterminated generated prompt section; manual migration required", ErrInvalidUserPrompt)
	}
	return strings.Join(kept, "\n"), nil
}
