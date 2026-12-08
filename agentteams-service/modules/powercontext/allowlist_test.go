package powercontext

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestProxyRoutesMatchAllowlist cross-checks the Go route table (proxyRoutes)
// against allowlist.json so the two cannot drift apart silently:
//
//   - every Go route must be covered by an allowlist prefix (a new proxied
//     route that is not in the manifest fails);
//   - every allowlist prefix must cover at least one Go route (a dead
//     manifest prefix fails);
//   - allowlist "exact" entries must be a Go route, with the single
//     documented exception "/health/ready": the PC-side health endpoint
//     exposed by the manifest for the module Health check, not proxied.
func TestProxyRoutesMatchAllowlist(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("allowlist.json"))
	if err != nil {
		t.Fatalf("read allowlist.json: %v", err)
	}
	var al struct {
		Prefixes []string `json:"prefixes"`
		Exact    []string `json:"exact"`
	}
	if err := json.Unmarshal(raw, &al); err != nil {
		t.Fatalf("parse allowlist.json: %v", err)
	}
	if len(al.Prefixes) == 0 {
		t.Fatal("allowlist.json has no prefixes")
	}
	for _, rt := range proxyRoutes {
		covered := false
		for _, p := range al.Prefixes {
			if allowlistCovers(p, routePath(rt)) {
				covered = true
				break
			}
		}
		if !covered {
			t.Errorf("route %s %s is not covered by any allowlist prefix", rt.method, routePath(rt))
		}
	}
	for _, p := range al.Prefixes {
		covered := false
		for _, rt := range proxyRoutes {
			if allowlistCovers(p, routePath(rt)) {
				covered = true
				break
			}
		}
		if !covered {
			t.Errorf("allowlist prefix %s matches no proxied route", p)
		}
	}
	for _, e := range al.Exact {
		if e == "/health/ready" {
			continue
		}
		found := false
		for _, rt := range proxyRoutes {
			if routePath(rt) == e {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("allowlist exact %s matches no proxied route", e)
		}
	}
}

// allowlistCovers reports whether manifest prefix p covers route path c.
// A prefix without a trailing slash matches only the identical path or a
// full path segment (so "/a/b" never covers "/a/bc").
func allowlistCovers(prefix, c string) bool {
	if prefix == c {
		return true
	}
	if !strings.HasPrefix(c, prefix) {
		return false
	}
	if strings.HasSuffix(prefix, "/") {
		return len(c) > len(prefix)
	}
	return c[len(prefix)] == '/'
}

// routePath renders a Go route's internal projection path.
func routePath(rt route) string {
	return "/" + strings.Join(rt.pattern, "/")
}
