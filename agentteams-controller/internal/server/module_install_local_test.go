package server

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func writeTestPluginZip(t *testing.T, dir, name, id, version string) (string, string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	manifest, _ := json.Marshal(map[string]string{"id": id, "version": version})
	f, err := zw.Create("plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(manifest); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return path, hex.EncodeToString(sum[:])
}

func TestPrepareLocalArtifact(t *testing.T) {
	root := t.TempDir()
	t.Setenv("AGENTTEAMS_PLUGIN_ARTIFACT_DIR", root)
	moduleDir := filepath.Join(root, "teamharness", "0.1.2-alpha.6")
	_, sum := writeTestPluginZip(t, moduleDir, "teamharness-qwenpaw-0.1.2-alpha.6.zip", "teamharness", "0.1.2-alpha.6")
	m := &moduleInstaller{}
	version, name, pluginID, data, status, msg := m.prepareLocalArtifact(context.Background(), "teamharness", moduleInstallRequest{
		Module: "teamharness", Source: "local", Version: "0.1.2-alpha.6", SHA256: sum,
	})
	if status != 200 || data == nil || version != "0.1.2-alpha.6" || name == "" || pluginID != "teamharness" {
		t.Fatalf("prepare: status=%d msg=%s version=%s name=%s plugin=%s", status, msg, version, name, pluginID)
	}
	if _, _, _, _, status, _ := m.prepareLocalArtifact(context.Background(), "teamharness", moduleInstallRequest{
		Module: "teamharness", Source: "local", Version: "0.1.2-alpha.6", SHA256: "deadbeef",
	}); status != 502 {
		t.Fatalf("sha mismatch status=%d", status)
	}
	if _, _, _, _, status, _ := m.prepareLocalArtifact(context.Background(), "teamharness", moduleInstallRequest{
		Module: "teamharness", Source: "local", Version: "9.9.9",
	}); status != 404 {
		t.Fatalf("missing status=%d", status)
	}
	if _, _, _, _, status, _ := m.prepareLocalArtifact(context.Background(), "teamharness", moduleInstallRequest{
		Module: "teamharness", Source: "local", Version: "0.1.2-alpha.6", Artifact: "../escape.zip",
	}); status != 400 {
		t.Fatalf("traversal status=%d", status)
	}
}

func TestPrepareLocalArtifactSupportsDistinctPluginID(t *testing.T) {
	root := t.TempDir()
	t.Setenv("AGENTTEAMS_PLUGIN_ARTIFACT_DIR", root)
	module := "qwenpaw-qwencode-bridge"
	version := "0.4.0"
	artifact := "qwenpaw-qwencode-bridge-0.4.0.zip"
	moduleDir := filepath.Join(root, module, version)
	_, sum := writeTestPluginZip(t, moduleDir, artifact, "qwen-code-bridge", version)

	m := &moduleInstaller{}
	gotVersion, gotName, gotPluginID, data, status, msg := m.prepareLocalArtifact(context.Background(), module, moduleInstallRequest{
		Module: module, PluginID: "qwen-code-bridge", Source: "local",
		Version: version, Artifact: artifact, SHA256: sum,
	})
	if status != 200 || data == nil || gotVersion != version || gotName != artifact || gotPluginID != "qwen-code-bridge" {
		t.Fatalf("prepare bridge: status=%d msg=%s version=%s name=%s plugin=%s", status, msg, gotVersion, gotName, gotPluginID)
	}

	if _, _, _, _, status, _ := m.prepareLocalArtifact(context.Background(), module, moduleInstallRequest{
		Module: module, PluginID: "wrong-plugin", Source: "local", Version: version, Artifact: artifact,
	}); status != 502 {
		t.Fatalf("pluginId/manifest mismatch status=%d", status)
	}

	if _, _, _, _, status, _ := m.prepareLocalArtifact(context.Background(), module, moduleInstallRequest{
		Module: module, PluginID: "../escape", Source: "local", Version: version, Artifact: artifact,
	}); status != 400 {
		t.Fatalf("invalid pluginId status=%d", status)
	}
}

func TestInstallLocalBridgeUsesPluginIDForPreviousVersionAndUpload(t *testing.T) {
	root := t.TempDir()
	t.Setenv("AGENTTEAMS_PLUGIN_ARTIFACT_DIR", root)
	module := "qwenpaw-qwencode-bridge"
	version := "0.4.0"
	artifact := "qwenpaw-qwencode-bridge-0.4.0.zip"
	_, sum := writeTestPluginZip(t, filepath.Join(root, module, version), artifact, "qwen-code-bridge", version)

	var paths []string
	c := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/plugins":
			return testResp(200, `[{"id":"qwen-code-bridge","version":"0.3.0","loaded":true}]`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/plugins/upload":
			return testResp(200, `{"id":"qwen-code-bridge","version":"0.4.0","loaded":true}`), nil
		default:
			return testResp(404, "not found"), nil
		}
	})}
	m := &moduleInstaller{http: c}
	loaded, prev, status, msg := m.installOne(context.Background(), "http://worker.test", module, moduleInstallRequest{
		Module: module, PluginID: "qwen-code-bridge", Source: "local",
		Version: version, Artifact: artifact, SHA256: sum,
	})
	if status != 200 || !loaded || prev != "0.3.0" {
		t.Fatalf("status=%d loaded=%v previous=%q msg=%s", status, loaded, prev, msg)
	}
	if len(paths) != 2 || paths[0] != "GET /api/plugins" || paths[1] != "POST /api/plugins/upload" {
		t.Fatalf("upstream calls=%v", paths)
	}
}
