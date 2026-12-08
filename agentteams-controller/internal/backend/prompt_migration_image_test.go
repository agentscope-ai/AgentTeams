package backend

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestPromptMigrationImageVersion(t *testing.T) {
	tests := []struct {
		image   string
		allowDV bool
		want    bool
	}{
		{image: "registry:5000/harness:1.3.0"},
		{image: "registry:5000/harness:1.2.99"},
		{image: "registry:5000/harness:1.3.1", want: true},
		{image: "registry:5000/harness:v1.10.0", want: true},
		{image: "registry:5000/harness:2.0.0", want: true},
		{image: "registry:5000/harness:1.4.0-rc.1"},
		{image: "registry:5000/harness:latest"},
		{image: "registry:5000/harness"},
		{image: "harness:1.3"},
		{image: "harness:01.3.1"},
		{image: "harness@sha256:abcdef"},
		{image: "harness:1.3.1@sha256:abcdef", want: true},
		{image: "harness:1.3.0-DV"},
		{image: "harness:1.3.0-DV-20261208"},
		{image: "harness:1.3.0-DV", allowDV: true, want: true},
		{image: "harness:1.3.0-DV-20261208", allowDV: true, want: true},
		{image: "harness:1.3.0-DV-", allowDV: true},
		{image: "harness:1.3.0-DVfake", allowDV: true},
		{image: "harness:1.2.9-DV-test", allowDV: true},
		{image: "harness:1.4.0-rc.1", allowDV: true},
		{image: "harness:1.3.0", allowDV: true},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%s/local=%t", tc.image, tc.allowDV), func(t *testing.T) {
			if got := promptMigrationImageVersion(tc.image, tc.allowDV); got != tc.want {
				t.Fatalf("eligible = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestDockerWorkspacePromptMigrationImage(t *testing.T) {
	for _, tc := range []struct {
		name, runtime, image, capability string
		status                           int
		allowDV, inspect, wantID, fail   bool
	}{
		{name: "old release", runtime: RuntimeCodex, image: "codex:1.3.0"},
		{name: "DV defaults off", runtime: RuntimeCodex, image: "codex:1.3.0-DV"},
		{name: "OpenClaw", runtime: RuntimeOpenClaw, image: "openclaw:1.3.1"},
		{name: "eligible release", runtime: RuntimeCodex, image: "codex:1.3.1", capability: "1", inspect: true, wantID: true},
		{name: "eligible local", runtime: RuntimeCodex, image: "codex:1.3.0-DV", capability: "1", allowDV: true, inspect: true, wantID: true},
		{name: "missing capability", runtime: RuntimeCodex, image: "codex:1.3.1", inspect: true},
		{name: "unknown prompt version", runtime: RuntimeCodex, image: "codex:1.3.1", capability: "2", inspect: true},
		{name: "unavailable image", runtime: RuntimeCodex, image: "codex:1.3.1", status: http.StatusNotFound, inspect: true},
		{name: "inspect failed", runtime: RuntimeCodex, image: "codex:1.3.1", status: http.StatusServiceUnavailable, inspect: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const imageID = "sha256:exact-image"
			var calls atomic.Int32
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodGet || r.URL.Path != "/images/"+tc.image+"/json" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				fmt.Fprintf(w, `{"Id":%q,"Config":{"Labels":{"io.agentteams.harness.workspace-prompt-version":%q}}}`, imageID, tc.capability)
			}))
			t.Cleanup(daemon.Close)
			d := newTestDockerBackend(t, daemon.URL)
			id, err := d.WorkspacePromptMigrationImage(t.Context(), tc.runtime, tc.image, tc.allowDV)
			if calls := calls.Load(); (err != nil) != tc.fail || (id == imageID) != tc.wantID || (calls > 0) != tc.inspect {
				t.Fatalf("id=%q err=%v inspect calls=%d", id, err, calls)
			}
		})
	}
}
