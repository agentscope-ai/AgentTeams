package main

// Tests for the module proxy limits configuration and for the HTTP
// face body-cap exemption that lets explicitly configured upload routes reach
// the module proxy (MFGraph 1 GiB upload path).

import (
	"net/http"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/supervisor"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

func TestModuleProxyLimitsEnv(t *testing.T) {
	t.Setenv("AGENTTEAMS_MODULE_PROXY_MAX_BODY", "1048576")
	t.Setenv("AGENTTEAMS_MODULE_PROXY_TIMEOUT", "45s")
	t.Setenv("AGENTTEAMS_MODULE_PROXY_ROUTE_MAX_BODY",
		"/internal/v1/mfgraph/objects/=1073741824, /internal/v1/mfgraph/uploads/=1073741824,broken,relative=10,/nope=0")
	t.Setenv("AGENTTEAMS_MODULE_PROXY_ROUTE_TIMEOUT",
		"/internal/v1/mfgraph/objects/=600s,/internal/v1/mfgraph/uploads/=10m,broken,/nope=0s")

	limits := moduleProxyLimits()
	if limits.MaxBody != 1048576 {
		t.Fatalf("MaxBody = %d", limits.MaxBody)
	}
	if limits.Timeout != 45*time.Second {
		t.Fatalf("Timeout = %v", limits.Timeout)
	}
	wantBody := map[string]int64{
		"/internal/v1/mfgraph/objects/": 1073741824,
		"/internal/v1/mfgraph/uploads/": 1073741824,
	}
	if len(limits.RouteMaxBody) != len(wantBody) {
		t.Fatalf("RouteMaxBody = %v", limits.RouteMaxBody)
	}
	for k, v := range wantBody {
		if limits.RouteMaxBody[k] != v {
			t.Fatalf("RouteMaxBody[%q] = %d want %d", k, limits.RouteMaxBody[k], v)
		}
	}
	wantTimeout := map[string]time.Duration{
		"/internal/v1/mfgraph/objects/": 600 * time.Second,
		"/internal/v1/mfgraph/uploads/": 10 * time.Minute,
	}
	if len(limits.RouteTimeout) != len(wantTimeout) {
		t.Fatalf("RouteTimeout = %v", limits.RouteTimeout)
	}
	for k, v := range wantTimeout {
		if limits.RouteTimeout[k] != v {
			t.Fatalf("RouteTimeout[%q] = %v want %v", k, limits.RouteTimeout[k], v)
		}
	}
}

func TestModuleProxyLimitsDefaults(t *testing.T) {
	t.Setenv("AGENTTEAMS_MODULE_PROXY_MAX_BODY", "")
	t.Setenv("AGENTTEAMS_MODULE_PROXY_TIMEOUT", "")
	t.Setenv("AGENTTEAMS_MODULE_PROXY_ROUTE_MAX_BODY", "")
	t.Setenv("AGENTTEAMS_MODULE_PROXY_ROUTE_TIMEOUT", "")
	limits := moduleProxyLimits()
	if limits.MaxBody != 0 || limits.Timeout != 0 || len(limits.RouteMaxBody) != 0 || len(limits.RouteTimeout) != 0 {
		t.Fatalf("default limits = %+v, want zero value", limits)
	}
}

// TestModuleProxyBodyExemptOnlyForOptedInRoutes: the 1 MiB process guard is
// bypassed only for a mounted module proxy route that explicitly configured a
// larger body cap; normal routes and unconfigured proxy routes are unchanged.
func TestModuleProxyBodyExemptOnlyForOptedInRoutes(t *testing.T) {
	limits := supervisor.ProxyLimits{
		RouteMaxBody: map[string]int64{
			"/internal/v1/mfgraph/objects/": 1 << 30,
			"/internal/v1/mfgraph/uploads/": 1 << 30,
		},
		RouteTimeout: map[string]time.Duration{
			"/internal/v1/mfgraph/objects/": 10 * time.Minute,
		},
	}
	mounts := []string{"/internal/v1/", "/internal/v1/mfgraph/"}
	cases := []struct {
		path string
		want bool
	}{
		{"/internal/v1/mfgraph/objects/ws1", true},
		{"/internal/v1/mfgraph/uploads/ws1", true},
		{"/internal/v1/mfgraph/workspaces", false}, // inside the proxy, no explicit body cap
		{"/internal/v1/tasks", false},              // taskforge proxy route, no explicit body cap
		{"/api/v1/workers", false},                 // normal HTTP route
	}
	for _, tc := range cases {
		if got := moduleProxyBodyExempt(limits, mounts, tc.path); got != tc.want {
			t.Fatalf("moduleProxyBodyExempt(%q) = %v want %v", tc.path, got, tc.want)
		}
	}

	// Explicit route cap outside any mounted module proxy is not exempt.
	if got := moduleProxyBodyExempt(limits, nil, "/internal/v1/mfgraph/objects/ws1"); got {
		t.Fatal("exempt without a mounted module proxy")
	}
	// A global module body cap covers every route of the mounted proxy.
	global := supervisor.ProxyLimits{MaxBody: 16 << 20}
	if !moduleProxyBodyExempt(global, mounts, "/internal/v1/tasks") {
		t.Fatal("global module cap must exempt mounted proxy routes")
	}
	if got := moduleProxyBodyExempt(global, mounts, "/api/v1/workers"); got {
		t.Fatal("global module cap must not exempt normal HTTP routes")
	}
	// The predicate is only intended for requests; it must not depend on them.
	_ = &http.Request{}
}

func TestResourceImportBodyExempt(t *testing.T) {
	if !resourceImportBodyExempt(resources.ProjectionImportPath) {
		t.Fatal("resource projection import must bypass the general body cap")
	}
	for _, path := range []string{"/api/v1/workers", "/internal/v1/workers/status", "/internal/v1/resources/import/extra"} {
		if resourceImportBodyExempt(path) {
			t.Fatalf("path %q must not be exempt", path)
		}
	}
}
func TestMFGraphProxyDefaultsEnableLargeUploadRoutes(t *testing.T) {
	var limits supervisor.ProxyLimits
	applyMFGraphProxyDefaults(&limits)
	for _, prefix := range []string{"/internal/v1/mfgraph/objects/", "/internal/v1/mfgraph/uploads/"} {
		if limits.RouteMaxBody[prefix] != 1<<30 {
			t.Fatalf("route body %s = %d", prefix, limits.RouteMaxBody[prefix])
		}
		if limits.RouteTimeout[prefix] != 600*time.Second {
			t.Fatalf("route timeout %s = %v", prefix, limits.RouteTimeout[prefix])
		}
	}
	if !moduleProxyBodyExempt(limits, []string{"/internal/v1/mfgraph/"}, "/internal/v1/mfgraph/objects/ws1") {
		t.Fatal("default MFGraph object route was not exempt from the 1 MiB HTTP guard")
	}
	if moduleProxyBodyExempt(limits, []string{"/internal/v1/mfgraph/"}, "/internal/v1/mfgraph/workspaces") {
		t.Fatal("default MFGraph workspace route must stay under the general HTTP guard")
	}
	overridden := supervisor.ProxyLimits{
		RouteMaxBody: map[string]int64{"/internal/v1/mfgraph/objects/": 4 << 20},
		RouteTimeout: map[string]time.Duration{"/internal/v1/mfgraph/objects/": 30 * time.Second},
	}
	applyMFGraphProxyDefaults(&overridden)
	if overridden.RouteMaxBody["/internal/v1/mfgraph/objects/"] != 4<<20 ||
		overridden.RouteTimeout["/internal/v1/mfgraph/objects/"] != 30*time.Second {
		t.Fatal("explicit MFGraph proxy limits must win")
	}
}
