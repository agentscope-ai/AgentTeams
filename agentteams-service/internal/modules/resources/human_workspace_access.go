package resources

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxWorkspaceAccessRules = 32
	maxWorkspaceAccessPaths = 16
)

// HumanWorkspaceAccess mirrors v1beta1.HumanWorkspaceAccess: per-team
// workspace grants extend the default set; restrictions narrow it and win.
type HumanWorkspaceAccess struct {
	Grants       []HumanWorkspaceAccessRule `json:"grants,omitempty"`
	Restrictions []HumanWorkspaceAccessRule `json:"restrictions,omitempty"`
}

type HumanWorkspaceAccessRule struct {
	Team  string   `json:"team"`
	Paths []string `json:"paths"`
	Mode  string   `json:"mode"`
}

func validateHumanWorkspaceAccess(wa *HumanWorkspaceAccess) error {
	if wa == nil {
		return nil
	}
	if err := validateWorkspaceAccessRuleList(wa.Grants, "grants", []string{"read", "readwrite"}); err != nil {
		return err
	}
	return validateWorkspaceAccessRuleList(wa.Restrictions, "restrictions", []string{"none", "read"})
}

func validateWorkspaceAccessRuleList(rules []HumanWorkspaceAccessRule, list string, allowedModes []string) error {
	if len(rules) > maxWorkspaceAccessRules {
		return fmt.Errorf("workspaceAccess.%s: at most %d rules are allowed", list, maxWorkspaceAccessRules)
	}
	seen := make(map[string]struct{}, len(rules))
	for i, rule := range rules {
		where := fmt.Sprintf("workspaceAccess.%s[%d]", list, i)
		if rule.Team == "" {
			return fmt.Errorf("%s: team must not be empty", where)
		}
		if _, dup := seen[rule.Team]; dup {
			return fmt.Errorf("%s: duplicate team %q; at most one rule per team in %s", where, rule.Team, list)
		}
		seen[rule.Team] = struct{}{}
		if len(rule.Paths) == 0 {
			return fmt.Errorf("%s: paths must contain at least 1 entry", where)
		}
		if len(rule.Paths) > maxWorkspaceAccessPaths {
			return fmt.Errorf("%s: paths must contain at most %d entries", where, maxWorkspaceAccessPaths)
		}
		validMode := false
		for _, m := range allowedModes {
			if rule.Mode == m {
				validMode = true
				break
			}
		}
		if !validMode {
			return fmt.Errorf("%s: mode must be one of %s", where, strings.Join(allowedModes, ", "))
		}
		for j, p := range rule.Paths {
			if err := validateWorkspaceAccessPath(p); err != nil {
				return fmt.Errorf("%s: paths[%d] %q: %v", where, j, p, err)
			}
		}
	}
	return nil
}

func validateWorkspaceAccessPath(p string) error {
	if !utf8.ValidString(p) {
		return fmt.Errorf("path contains invalid UTF-8")
	}
	if p == "" {
		return fmt.Errorf("path must not be empty")
	}
	for _, r := range p {
		if unicode.IsControl(r) {
			return fmt.Errorf("control characters are not allowed in paths")
		}
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("absolute paths are not allowed")
	}
	if strings.Contains(p, "\\") {
		return fmt.Errorf("backslashes are not allowed in paths")
	}
	if !strings.HasPrefix(p, "files/") {
		return fmt.Errorf("paths must start with files/ (memory/** and digest/** are never addressable)")
	}
	if strings.HasSuffix(p, "/") {
		return fmt.Errorf("paths must not end with /")
	}
	rel := strings.TrimPrefix(p, "files/")
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" {
			return fmt.Errorf("path contains an empty segment")
		}
		if seg == "." || seg == ".." {
			return fmt.Errorf("path segment %q is not allowed", seg)
		}
	}
	return nil
}
