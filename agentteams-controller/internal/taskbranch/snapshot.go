// Package taskbranch defines display-only Git observations. A snapshot never
// grants repository access and cannot authorize publication or acceptance.
package taskbranch

import (
	"path"
	"regexp"
	"strings"
	"unicode"
)

const MaxBytes = 1 << 20

type File struct {
	Path      string `json:"path"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Diff      string `json:"diff,omitempty"`
}
type Snapshot struct {
	Repo      string `json:"repo"`
	Directory string `json:"directory"`
	Base      string `json:"base"`
	BaseSHA   string `json:"baseSha"`
	Branch    string `json:"branch"`
	Head      string `json:"head"`
	Dirty     bool   `json:"dirty"`
	Files     []File `json:"files"`
}

var sha = regexp.MustCompile("^[a-f0-9]{40}$")
var name = regexp.MustCompile("^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$")
var ref = regexp.MustCompile("^[a-zA-Z0-9_][a-zA-Z0-9_./+-]{0,254}$")

func validRef(s string) bool {
	if !ref.MatchString(s) || strings.Contains(s, "..") || strings.HasSuffix(s, ".") {
		return false
	}
	for _, p := range strings.Split(s, "/") {
		if p == "" || strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".lock") {
			return false
		}
	}
	return true
}
func visiblePath(p string) bool {
	if len(p) > 4096 || strings.TrimSpace(p) != p || strings.ContainsAny(p, "\\:") || strings.IndexFunc(p, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0 {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if strings.TrimSpace(part) == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (s Snapshot) Valid() bool {
	org, repo, ok := strings.Cut(s.Repo, "/")
	if !ok || !name.MatchString(org) || !name.MatchString(repo) || !name.MatchString(s.Directory) || !validRef(s.Base) || !validRef(s.Branch) || s.Base == s.Branch || !sha.MatchString(s.BaseSHA) || !sha.MatchString(s.Head) || s.Files == nil || len(s.Files) > 512 {
		return false
	}
	seen := map[string]bool{}
	for _, f := range s.Files {
		p := f.Path
		if !visiblePath(p) || path.Clean(p) != p || seen[p] || f.Additions < 0 || f.Deletions < 0 || f.Additions > 1<<31 || f.Deletions > 1<<31 || (f.Diff != "" && !strings.HasPrefix(f.Diff, "diff --git ")) {
			return false
		}
		seen[p] = true
	}
	return true
}
