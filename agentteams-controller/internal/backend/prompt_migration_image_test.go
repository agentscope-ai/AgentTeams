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
		version string
		allowDV bool
		want    bool
	}{
		{version: "1.3.0"},
		{version: "1.2.99"},
		{version: "1.3.1", want: true},
		{version: "v1.10.0", want: true},
		{version: "2.0.0", want: true},
		{version: "1.4.0-rc.1"},
		{version: "latest"},
		{version: ""},
		{version: " 1.3.1"},
		{version: "1.3.1+build", want: true},
		{version: "1.3"},
		{version: "01.3.1"},
		{version: "1.3.0-DV"},
		{version: "1.3.0-DV-20261208"},
		{version: "1.3.0-DV", allowDV: true, want: true},
		{version: "1.3.0-DV-20261208", allowDV: true, want: true},
		{version: "1.3.0-DV-", allowDV: true},
		{version: "1.3.0-DVfake", allowDV: true},
		{version: "1.2.9-DV-test", allowDV: true},
		{version: "1.4.0-rc.1", allowDV: true},
		{version: "1.3.0", allowDV: true},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%s/local=%t", tc.version, tc.allowDV), func(t *testing.T) {
			if got := eligiblePromptVersion(tc.version, tc.allowDV, false); got != tc.want {
				t.Fatalf("eligible = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestDockerWorkspacePromptMigrationImage(t *testing.T) {
	for _, tc := range []struct {
		name, runtime, image, version, capability string
		status                                    int
		allowDV, inspect, wantID, fail            bool
	}{
		{name: "old release under a newer tag", runtime: RuntimeCodex, image: "codex:1.3.1", version: "1.3.0", capability: "workspace-v1", inspect: true},
		{name: "DV defaults off", runtime: RuntimeCodex, image: "codex:test", version: "1.3.0-DV", capability: "workspace-v1", inspect: true},
		{name: "OpenClaw", runtime: RuntimeOpenClaw, image: "openclaw:1.3.1"},
		{name: "eligible release", runtime: RuntimeCodex, image: "codex:latest", version: "1.3.1", capability: "workspace-v1", inspect: true, wantID: true},
		{name: "digest-only release", runtime: RuntimeCodex, image: "codex@sha256:123abc", version: "v1.4.0", capability: "workspace-v1", inspect: true, wantID: true},
		{name: "eligible local", runtime: RuntimeCodex, image: "codex:test", version: "1.3.0-DV", capability: "workspace-v1", allowDV: true, inspect: true, wantID: true},
		{name: "missing version despite release tag", runtime: RuntimeCodex, image: "codex:1.3.1", capability: "workspace-v1", inspect: true},
		{name: "missing capability", runtime: RuntimeCodex, image: "codex:1.3.1", version: "1.3.1", inspect: true},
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
				fmt.Fprintf(w, `{"Id":%q,"Config":{"Labels":{"io.agentteams.harness.version":%q,"io.agentteams.harness.prompt-source":%q}}}`, imageID, tc.version, tc.capability)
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

func TestResolveWorkspacePromptImageChecksResolvedRelease(t *testing.T) {
	for _, tc := range []struct {
		version string
		wantID  bool
	}{
		{version: "1.3.0"},
		{version: "1.3.0-DV-20261208"},
		{version: "v1.3.1", wantID: true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			const imageID = "sha256:release-image"
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/images/codex:latest/json" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				fmt.Fprintf(w, `{"Id":%q,"Config":{"Labels":{"io.agentteams.harness.version":%q,"io.agentteams.harness.prompt-source":"workspace-v1"}}}`, imageID, tc.version)
			}))
			t.Cleanup(daemon.Close)
			d := newTestDockerBackend(t, daemon.URL)
			d.config.CodexWorkerImage = "codex:latest"
			id, err := d.ResolveWorkspacePromptImage(t.Context(), RuntimeCodex, "")
			if (id == imageID) != tc.wantID || (err == nil) != tc.wantID {
				t.Fatalf("resolved ID = %q, error = %v", id, err)
			}
		})
	}
}

func TestPreviewOnlyReplacesExistingWorkspacePromptImage(t *testing.T) {
	for _, tc := range []struct {
		version, capability string
		eligible            bool
	}{
		{"v1.3.2-preview-0b07bfd9", "workspace-v1", true},
		{"1.3.2-preview", "workspace-v1", true},
		{"1.3.2-preview-0b07bfd9", "", false},
		{"1.3.2-preview-0b07bfd9", "workspace-v2", false},
		{"1.3.0-preview", "workspace-v1", false},
		{"1.3.2-preview-other", "workspace-v1", false},
		{"1.3.2-rc.1", "workspace-v1", false},
		{" 1.3.2-preview", "workspace-v1", false},
	} {
		t.Run(tc.version+"/"+tc.capability, func(t *testing.T) {
			const imageID = "sha256:exact-preview"
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/images/qwenpaw:requested/json" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				fmt.Fprintf(w, `{"Id":%q,"Config":{"Labels":{"io.agentteams.harness.version":%q,"io.agentteams.harness.prompt-source":%q}}}`, imageID, tc.version, tc.capability)
			}))
			t.Cleanup(daemon.Close)
			d := newTestDockerBackend(t, daemon.URL)
			id, err := d.ResolveWorkspacePromptImage(t.Context(), RuntimeQwenPaw, "qwenpaw:requested")
			if (err == nil) != tc.eligible || (id == imageID) != tc.eligible {
				t.Fatalf("replacement id=%q err=%v", id, err)
			}
			id, err = d.PrepareWorkspacePromptMigrationImage(t.Context(), RuntimeQwenPaw, "qwenpaw:requested")
			if err != nil || id != "" {
				t.Fatalf("legacy migration id=%q err=%v", id, err)
			}
		})
	}
}
