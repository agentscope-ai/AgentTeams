//go:build e2e

package server

// Controller module-install e2e (night matrix row 12 / design 67 beta
// gate "controller 安装包验证"): the real install pipeline — index
// resolution, artifact download, sha256 verification, zip identity
// check, upload to a real QwenPaw app, load confirmation — against a
// real (ephemeral) QwenPaw container, with the local MillForge release
// tree standing in for the raw-content host via the documented
// transport-retarget test pattern (millforge_index.go: tests retarget
// the fetch at an httptest server in the client transport, leaving the
// allowlist map untouched).
//
// The k8s lookup and auth plumbing around the HTTP route are pinned by
// the unit suite; this test exercises everything from prepareArtifact
// onward, which is the part that touches real network peers and real
// artifacts.
//
// Env (all required; the test skips when unset so the normal suite is
// unaffected):
//
//   - AGENTTEAMS_CTL_E2E_QWENPAW_URL  base URL of the live qwenpaw app (e.g. http://127.0.0.1:18188)
//   - AGENTTEAMS_CTL_E2E_MILLFORGE_DIR local MillForge repo (releases/ tree)
//   - AGENTTEAMS_CTL_E2E_RESULT       optional JSON result path
//
// Core assertion (default stable behavior): a request WITHOUT a channel
// field must resolve against the STABLE index (installing the stable
// latest), never against alpha; alpha.5 installs only when channel=alpha
// is explicit.

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newE2ERetargetClient rewrites requests destined for the
// raw-content allowlisted hosts onto the local index server; every
// other request (the qwenpaw app URL) passes through untouched.
func newE2ERetargetClient(localHost string) *http.Client {
	base := http.DefaultTransport
	return &http.Client{
		Timeout: 120 * time.Second,
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if millforgeIndexAllowedHosts[r.URL.Host] {
				r = r.Clone(r.Context())
				r.URL.Scheme = "http"
				r.URL.Host = localHost
			}
			return base.RoundTrip(r)
		}),
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// e2eMillforgeServer serves the real MillForge releases tree at the
// raw-content paths the controller composes. The tamper flag (scenario
// 3) corrupts one artifact byte so the sha gate is proven live.
func e2eMillforgeServer(t *testing.T, mfDir string) (*httptest.Server, *atomic.Bool) {
	t.Helper()
	tamper := &atomic.Bool{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		// Raw-content URLs are /<repo>/<ref>/releases/... ; the local
		// MillForge tree starts at releases/, so drop everything before it.
		var rel string
		for i, p := range parts {
			if p == "releases" {
				rel = strings.Join(parts[i:], "/")
				break
			}
		}
		if rel == "" || !strings.HasSuffix(rel, ".json") && !strings.HasSuffix(rel, ".zip") && !strings.HasSuffix(rel, ".tar.gz") {
			http.NotFound(w, r)
			return
		}
		fpath := filepath.Join(mfDir, filepath.FromSlash(rel))
		data, err := os.ReadFile(fpath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		// Corrupt only artifact bodies, never the index JSON.
		if tamper.Load() && len(data) > 1000 && (strings.HasSuffix(rel, ".zip") || strings.HasSuffix(rel, ".tar.gz")) {
			data = append([]byte(nil), data...)
			data[1000] ^= 0xff
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, tamper
}

func e2eAppPluginEntry(t *testing.T, base, id string) (version string, loaded bool, present bool) {
	t.Helper()
	resp, err := http.Get(base + "/api/plugins")
	if err != nil {
		t.Fatalf("GET %s/api/plugins: %v", base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/plugins = %d", resp.StatusCode)
	}
	var entries []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		t.Fatalf("decode /api/plugins: %v", err)
	}
	for _, e := range entries {
		if v, _ := e["id"].(string); v == id {
			ver, _ := e["version"].(string)
			ld, _ := e["loaded"].(bool)
			return ver, ld, true
		}
	}
	return "", false, false
}

func TestControllerModuleInstallE2E(t *testing.T) {
	qpURL := os.Getenv("AGENTTEAMS_CTL_E2E_QWENPAW_URL")
	mfDir := os.Getenv("AGENTTEAMS_CTL_E2E_MILLFORGE_DIR")
	if qpURL == "" || mfDir == "" {
		t.Skip("AGENTTEAMS_CTL_E2E_QWENPAW_URL / AGENTTEAMS_CTL_E2E_MILLFORGE_DIR not set (run via scripts/ctl-install-e2e.sh)")
	}
	if _, err := http.Get(qpURL + "/api/plugins"); err != nil {
		t.Skipf("qwenpaw app not reachable at %s: %v", qpURL, err)
	}

	srv, tamper := e2eMillforgeServer(t, mfDir)
	localHost := strings.TrimPrefix(srv.URL, "http://")
	cli := newE2ERetargetClient(localHost)
	m := &moduleInstaller{
		index:         &MillforgeIndexHandler{client: cli},
		http:          cli,
		workerBaseURL: func(string, map[string]string) string { return qpURL },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()

	var results []map[string]any
	record := func(name string, status int, msg, version, prev, evidence string, loaded, pass bool) {
		t.Logf("%s: status=%d msg=%q version=%s prev=%s loaded=%v pass=%v | %s", name, status, msg, version, prev, loaded, pass, evidence)
		results = append(results, map[string]any{
			"name": name, "status": status, "message": msg,
			"version": version, "previous_version": prev,
			"loaded": loaded, "pass": pass, "evidence": evidence,
		})
	}

	base := moduleInstallRequest{Source: "github", Module: "teamharness"}

	// Scenario 1 — default stable behavior: no channel in the body.
	// The pipeline must read the STABLE index and install the stable
	// latest (0.1.0), not the alpha latest.
	{
		loaded, prev, status, msg := m.installOne(ctx, qpURL, "teamharness", base)
		ver, appLoaded, present := e2eAppPluginEntry(t, qpURL, "teamharness")
		pass := status == http.StatusOK && loaded && msg == "" && present && ver == "0.1.0" && appLoaded
		record("default_channel_installs_stable", status, msg, "0.1.0", prev, fmt.Sprintf("app entry: version=%s loaded=%v present=%v", ver, appLoaded, present), loaded, pass)
		if !pass {
			t.Fatalf("default channel did not install stable 0.1.0: status=%d msg=%q app=%s/%v", status, msg, ver, appLoaded)
		}
	}

	// Scenario 2 — explicit alpha channel installs the real alpha.5 zip
	// on top of 0.1.0 (force semantics), previous_version reported.
	{
		s := base
		s.Channel = "alpha"
		s.Version = "0.1.2-alpha.5"
		loaded, prev, status, msg := m.installOne(ctx, qpURL, "teamharness", s)
		ver, appLoaded, present := e2eAppPluginEntry(t, qpURL, "teamharness")
		pass := status == http.StatusOK && loaded && prev == "0.1.0" && present && ver == "0.1.2-alpha.5" && appLoaded
		record("explicit_alpha_installs_alpha5", status, msg, "0.1.2-alpha.5", prev, fmt.Sprintf("app entry: version=%s loaded=%v present=%v", ver, appLoaded, present), loaded, pass)
		if !pass {
			t.Fatalf("explicit alpha install failed: status=%d msg=%q prev=%q app=%s/%v", status, msg, prev, ver, appLoaded)
		}
	}

	// Scenario 3 — the sha gate is live: one corrupted byte must be
	// rejected before upload, and the app state must not change.
	{
		tamper.Store(true)
		defer tamper.Store(false)
		loaded, prev, status, msg := m.installOne(ctx, qpURL, "teamharness", base)
		ver, appLoaded, _ := e2eAppPluginEntry(t, qpURL, "teamharness")
		pass := status == http.StatusBadGateway && strings.Contains(msg, "checksum mismatch") &&
			!loaded && ver == "0.1.2-alpha.5" && appLoaded
		record("tampered_artifact_rejected_by_sha_gate", status, msg, "", prev, fmt.Sprintf("app unchanged: version=%s loaded=%v", ver, appLoaded), loaded, pass)
		if !pass {
			t.Fatalf("tampered artifact not rejected as expected: status=%d msg=%q app=%s/%v", status, msg, ver, appLoaded)
		}
	}

	// Scenario 4 — unknown version: typed 404, nothing installed.
	{
		s := base
		s.Channel = "alpha"
		s.Version = "9.9.9"
		loaded, _, status, msg := m.installOne(ctx, qpURL, "teamharness", s)
		pass := status == http.StatusNotFound && !loaded && strings.Contains(msg, "version not found")
		record("unknown_version_404", status, msg, "9.9.9", "", "", loaded, pass)
		if !pass {
			t.Fatalf("unknown version: status=%d msg=%q", status, msg)
		}
	}

	// Scenario 5 — unknown module: typed 404.
	{
		s := base
		s.Module = "no-such-module"
		loaded, _, status, msg := m.installOne(ctx, qpURL, "no-such-module", s)
		pass := status == http.StatusNotFound && !loaded && strings.Contains(msg, "module not found")
		record("unknown_module_404", status, msg, "", "", "", loaded, pass)
		if !pass {
			t.Fatalf("unknown module: status=%d msg=%q", status, msg)
		}
	}

	// Evidence pin: the local alpha.5 zip must be a valid archive whose
	// sha256 matches the published release sha (checked against the
	// index by the orchestrator; here we pin it to the recorded value).
	zipPath := filepath.Join(mfDir, "releases", "teamharness", "0.1.2-alpha.5", "teamharness-qwenpaw-0.1.2-alpha.5.zip")
	data, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatalf("read local alpha.5 zip: %v", err)
	}
	sum := sha256.Sum256(data)
	zipSHA := hex.EncodeToString(sum[:])
	const wantSHA = "d71cfac1417e85735313c0f3a9ef8f7d5b6d89d5cb7b87f06d25c545610c019f"
	if !strings.EqualFold(zipSHA, wantSHA) {
		t.Fatalf("local alpha.5 zip sha %s != published %s", zipSHA, wantSHA)
	}
	if _, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatalf("alpha.5 zip unreadable: %v", err)
	}

	ver, appLoaded, _ := e2eAppPluginEntry(t, qpURL, "teamharness")
	out := map[string]any{
		"ts":                time.Now().UTC().Format(time.RFC3339),
		"qwenpaw_url":       qpURL,
		"millforge_dir":     mfDir,
		"alpha5_zip_sha":    zipSHA,
		"final_teamharness": map[string]any{"version": ver, "loaded": appLoaded},
		"scenarios":         results,
	}
	if p := os.Getenv("AGENTTEAMS_CTL_E2E_RESULT"); p != "" {
		b, _ := json.MarshalIndent(out, "", "  ")
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatalf("write result: %v", err)
		}
	}
	for _, s := range results {
		if p, _ := s["pass"].(bool); !p {
			t.Fatalf("scenario %v failed", s["name"])
		}
	}
}
