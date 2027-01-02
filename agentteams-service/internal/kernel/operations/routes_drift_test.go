package operations

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/notify"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/config"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// pathParam matches one mux path parameter ({id}, {uid}, {action}, ...). Path
// parameter names are cosmetic, so the drift gate compares route shapes.
var pathParam = regexp.MustCompile("\\{[a-z_]+\\}")

// normalize replaces every path parameter with "{}".
func normalize(pattern string) string {
	return pathParam.ReplaceAllString(pattern, "{}")
}

// dynamicTaskActions are the ten task transitions served by one wildcard route
// (mux: POST /internal/v1/tasks/{id}/{action}). adds the
// service-side completion action.
var dynamicTaskActions = map[string]bool{
	"prepare": true, "assign": true, "start": true, "submit": true, "accept": true,
	"reject": true, "cancel": true, "block": true, "restore": true,
	"complete": true,
}

// catalogRoute maps a catalog operation onto the route this service serves it
// at. task operations are declared at their public /api/v1 paths but served on
// the internal mux (the gateway forwards /api/v1/x to /internal/v1/x), so the
// prefix is rewritten for that module only; resources and config operations
// are declared at their actual served paths (public /api/v1 faces and the
// /internal/v1/config subtree) and are used as-is. The canonical :restore /
// :decide suffixes become real path segments or are trimmed where the mux
// accepts both spellings, and the nine action endpoints share one wildcard.
func catalogRoute(op Operation, module string) (method, pattern string) {
	method, pattern = op.Method, op.Path
	if module == "task" && strings.HasPrefix(pattern, "/api/v1/") {
		pattern = "/internal/v1/" + strings.TrimPrefix(pattern, "/api/v1/")
	}
	pattern = strings.TrimSuffix(pattern, ":restore")
	pattern = strings.Replace(pattern, ":decide", "/decide", 1)
	if method == "POST" && strings.HasPrefix(pattern, "/internal/v1/tasks/{id}/") {
		rest := strings.TrimPrefix(pattern, "/internal/v1/tasks/{id}/")
		if dynamicTaskActions[rest] {
			pattern = "/internal/v1/tasks/{id}/{action}"
		}
	}
	return method, pattern
}

func registeredRoutes() map[string]bool {
	out := map[string]bool{"GET /internal/v1/operations": true} // mounted in cmd/agentteams-service
	for _, r := range task.Routes {
		out[r.Method+" "+normalize(r.Pattern)] = true
	}
	for _, r := range task.InternalRoutes {
		out[r.Method+" "+normalize(r.Pattern)] = true
	}
	for _, r := range notify.Routes {
		out[r.Method+" "+normalize(r.Pattern)] = true
	}
	for _, r := range resources.Routes {
		out[r.Method+" "+normalize(r.Pattern)] = true
	}
	for _, r := range config.Routes {
		out[r.Method+" "+normalize(r.Pattern)] = true
	}
	return out
}

// TestCatalogMapsToRegisteredRoutes is the catalog -> mux half of the drift
// gate: every catalog operation of every module must resolve to a route this
// service serves.
func TestCatalogMapsToRegisteredRoutes(t *testing.T) {
	routes := registeredRoutes()
	for _, name := range Modules() {
		c, err := LoadModule(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range c.Operations {
			method, pattern := catalogRoute(op, name)
			if !routes[method+" "+normalize(pattern)] {
				t.Errorf("operation %s (%s %s) maps to unregistered route %s %s", op.Name, op.Method, op.Path, method, pattern)
			}
		}
	}
}

// TestRegisteredRoutesAreCataloguedOrExempt is the mux -> catalog half: adding
// a route without a catalog entry (or removing an operation while its route
// stays) fails here instead of silently drifting. It covers every module's
// declared route table (task, notify, resources, config) against the union of
// all module catalogs.
func TestRegisteredRoutesAreCataloguedOrExempt(t *testing.T) {
	covered := map[string]bool{}
	for _, name := range Modules() {
		c, err := LoadModule(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range c.Operations {
			method, pattern := catalogRoute(op, name)
			covered[method+" "+normalize(pattern)] = true
		}
	}
	exempt := map[string]bool{
		"GET /internal/v1/healthz":         true, // liveness probe, not an operation
		"POST /internal/v1/approvals/{id}": true, // decide alias; catalog covers the canonical /decide path
	}
	check := func(method, pattern string) {
		key := method + " " + normalize(pattern)
		if !covered[key] && !exempt[method+" "+pattern] {
			t.Errorf("route %s is not in the operation catalog and not exempt", key)
		}
	}
	for _, r := range task.Routes {
		check(r.Method, r.Pattern)
	}
	for _, r := range task.InternalRoutes {
		check(r.Method, r.Pattern)
	}
	for _, r := range notify.Routes {
		check(r.Method, r.Pattern)
	}
	for _, r := range resources.Routes {
		check(r.Method, r.Pattern)
	}
	for _, r := range config.Routes {
		check(r.Method, r.Pattern)
	}
}

// canonRoute is the shared route-shape key: normalize path parameters, then
// fold the nine concrete task-transition routes onto the single wildcard the
// static table uses (mirroring catalogRoute).
func canonRoute(method, pattern string) string {
	n := normalize(pattern)
	if method == "POST" && strings.HasPrefix(n, "/internal/v1/tasks/{}/") {
		rest := strings.TrimPrefix(n, "/internal/v1/tasks/{}/")
		if dynamicTaskActions[rest] {
			n = "/internal/v1/tasks/{}/{}"
		}
	}
	return method + " " + n
}

// TestRegisterAtMatchesStaticRoutes is the mechanism half of the drift gate:
// it registers the real task handler on a fresh mux and requires the live
// registration set and the static Routes table to agree exactly, both
// directions. A route registered in RegisterAt but never listed (or listed
// but never registered) fails here, which the catalog halves alone cannot
// see because they only read the static table.
func TestRegisterAtMatchesStaticRoutes(t *testing.T) {
	h := &task.Handler{}
	m := http.NewServeMux()
	h.RegisterAt(m, "/internal/v1")
	liveCount := map[string]int{}
	for _, r := range h.RegisteredRoutes() {
		liveCount[canonRoute(r.Method, r.Pattern)]++
	}
	for k, n := range liveCount {
		if k == "POST /internal/v1/tasks/{}/{}" {
			if n != len(dynamicTaskActions) {
				t.Errorf("expected %d concrete task-transition routes, saw %d", len(dynamicTaskActions), n)
			}
		} else if n > 1 {
			t.Errorf("duplicate live route %s (%d registrations)", k, n)
		}
	}
	liveSet := map[string]bool{}
	for k := range liveCount {
		liveSet[k] = true
	}
	staticSet := map[string]bool{}
	for _, r := range task.Routes {
		staticSet[canonRoute(r.Method, r.Pattern)] = true
	}
	for k := range liveSet {
		if !staticSet[k] {
			t.Errorf("route %s is registered by RegisterAt but missing from the static Routes table", k)
		}
	}
	for k := range staticSet {
		if !liveSet[k] {
			t.Errorf("static route %s is not registered by RegisterAt", k)
		}
	}
}
