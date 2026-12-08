package supervisor

import (
	"testing"
	"time"
)

func TestProxyLimitsBodyLimit(t *testing.T) {
	cases := []struct {
		name string
		lim  ProxyLimits
		path string
		want int64
	}{
		{"default", ProxyLimits{}, "/internal/v1/tasks", 8 << 20},
		{"module cap", ProxyLimits{MaxBody: 1 << 20}, "/internal/v1/tasks", 1 << 20},
		{"route override", ProxyLimits{MaxBody: 1 << 20, RouteMaxBody: map[string]int64{"/internal/v1/uploads/": 64 << 20}}, "/internal/v1/uploads/x", 64 << 20},
		{"longest prefix wins", ProxyLimits{RouteMaxBody: map[string]int64{"/internal/v1/": 2 << 20, "/internal/v1/uploads/": 32 << 20}}, "/internal/v1/uploads/y", 32 << 20},
		{"no match falls back", ProxyLimits{RouteMaxBody: map[string]int64{"/internal/v1/uploads/": 32 << 20}}, "/internal/v1/tasks", 8 << 20},
	}
	for _, tc := range cases {
		if got := tc.lim.bodyLimit(tc.path); got != tc.want {
			t.Fatalf("%s: limit(%q) = %d want %d", tc.name, tc.path, got, tc.want)
		}
	}
	if (ProxyLimits{Timeout: time.Second}).Timeout != time.Second {
		t.Fatal("timeout field")
	}
}

func TestProxyLimitsTimeoutFor(t *testing.T) {
	cases := []struct {
		name string
		lim  ProxyLimits
		path string
		want time.Duration
	}{
		{"default", ProxyLimits{}, "/internal/v1/mfgraph/objects/x", 0},
		{"module timeout", ProxyLimits{Timeout: 45 * time.Second}, "/internal/v1/mfgraph/workspaces", 45 * time.Second},
		{"route timeout", ProxyLimits{Timeout: 45 * time.Second, RouteTimeout: map[string]time.Duration{"/internal/v1/mfgraph/objects/": 600 * time.Second}}, "/internal/v1/mfgraph/objects/x", 600 * time.Second},
		{"longest prefix wins", ProxyLimits{RouteTimeout: map[string]time.Duration{"/internal/v1/": 60 * time.Second, "/internal/v1/mfgraph/objects/": 600 * time.Second}}, "/internal/v1/mfgraph/objects/x", 600 * time.Second},
		{"no route match falls back", ProxyLimits{Timeout: 45 * time.Second, RouteTimeout: map[string]time.Duration{"/internal/v1/mfgraph/objects/": 600 * time.Second}}, "/internal/v1/tasks", 45 * time.Second},
	}
	for _, tc := range cases {
		if got := tc.lim.timeoutFor(tc.path); got != tc.want {
			t.Fatalf("%s: timeoutFor(%q) = %v want %v", tc.name, tc.path, got, tc.want)
		}
	}
}

func TestProxyLimitsExplicitBodyLimit(t *testing.T) {
	cases := []struct {
		name string
		lim  ProxyLimits
		path string
		want bool
	}{
		{"default", ProxyLimits{}, "/internal/v1/mfgraph/objects/x", false},
		{"module cap", ProxyLimits{MaxBody: 1 << 20}, "/internal/v1/tasks", true},
		{"route override", ProxyLimits{RouteMaxBody: map[string]int64{"/internal/v1/mfgraph/objects/": 1 << 30}}, "/internal/v1/mfgraph/objects/x", true},
		{"route no match", ProxyLimits{RouteMaxBody: map[string]int64{"/internal/v1/mfgraph/objects/": 1 << 30}}, "/internal/v1/mfgraph/workspaces", false},
		{"timeout is not a body cap", ProxyLimits{RouteTimeout: map[string]time.Duration{"/internal/v1/mfgraph/objects/": time.Minute}}, "/internal/v1/mfgraph/objects/x", false},
	}
	for _, tc := range cases {
		if got := tc.lim.ExplicitBodyLimit(tc.path); got != tc.want {
			t.Fatalf("%s: ExplicitBodyLimit(%q) = %v want %v", tc.name, tc.path, got, tc.want)
		}
	}
}
