package agentconfig

import (
	"strings"
)

// MergeBuiltinSection refreshes only the managed block in a legacy AGENTS.md.
func MergeBuiltinSection(target, source string) string {
	_, body := ExtractFrontmatter(source)
	return refreshPromptBlock(target, body, BuiltinHeader, BuiltinStart, BuiltinEnd)
}

// MergeSoulTemplate refreshes the role template without replacing custom text.
func MergeSoulTemplate(target, rendered string) string {
	return refreshPromptBlock(target, rendered, SoulTemplateHeader, SoulTemplateStart, SoulTemplateEnd)
}

func refreshPromptBlock(target, body, header, start, end string) string {
	block := header + "\n" + strings.TrimRight(body, "\n") + "\n\n" + end
	merged, err := rewritePromptSections(target, map[string]string{start: end}, &block)
	if err != nil {
		// Do not guess which text belongs to the user when markers are damaged.
		return target
	}
	return merged
}

// ExtractFrontmatter separates YAML frontmatter from the body.
// Returns (frontmatter, body). If no frontmatter, frontmatter is empty.
func ExtractFrontmatter(content string) (string, string) {
	lines := strings.Split(content, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return "", content
	}

	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			fm := strings.Join(lines[:i+1], "\n")
			body := ""
			if i+1 < len(lines) {
				body = strings.Join(lines[i+1:], "\n")
			}
			return fm, strings.TrimLeft(body, "\n")
		}
	}

	return "", content
}
