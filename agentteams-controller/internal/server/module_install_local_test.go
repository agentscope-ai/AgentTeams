package server

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
