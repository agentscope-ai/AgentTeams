package module

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func writeBundle(t *testing.T, dir, name, body string, tamper bool) *BundleManifest {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "dist", name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err := FileSHA256(p)
	if err != nil {
		t.Fatal(err)
	}
	if tamper {
		sum = "deadbeef"
	}
	return &BundleManifest{
		Module: "powercontext", Version: "1.0.0", Channel: "alpha",
		Files: []BundleFile{{Name: filepath.Join("dist", name), SHA256: sum, Size: int64(len(body))}},
	}
}

func TestBundleVerify(t *testing.T) {
	dir := t.TempDir()
	m := writeBundle(t, dir, "pc.whl", "wheel-bytes", false)
	if err := m.Verify(dir); err != nil {
		t.Fatalf("verify: %v", err)
	}
	tampered := writeBundle(t, dir, "pc.whl", "wheel-bytes", true)
	if err := tampered.Verify(dir); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("tampered error = %v", err)
	}
}

func TestBundleRejectsUnsafeAndMissing(t *testing.T) {
	dir := t.TempDir()
	m := writeBundle(t, dir, "pc.whl", "x", false)
	m.Files[0].Name = "../escape.whl"
	if err := m.Verify(dir); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("escape error = %v", err)
	}
	m2 := writeBundle(t, dir, "pc.whl", "x", false)
	m2.Files[0].Name = "dist/missing.whl"
	if err := m2.Verify(dir); err == nil {
		t.Fatalf("missing file should fail")
	}
}

func TestLoadManifest(t *testing.T) {
	dir := t.TempDir()
	m := writeBundle(t, dir, "pc.whl", "x", false)
	raw, _ := json.Marshal(m)
	path := filepath.Join(dir, "bundle.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadManifest(path)
	if err != nil || got.Module != "powercontext" {
		t.Fatalf("load = %+v %v", got, err)
	}
	var bad BundleManifest
	bad.Module = "pc"
	raw, _ = json.Marshal(bad)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifest(path); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("invalid manifest error = %v", err)
	}
}

func TestManifestV2(t *testing.T) {
	root := t.TempDir()
	content := "hello"
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "mod"), []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	man := map[string]any{
		"module": "powercontext", "version": "1.5.2", "channel": "alpha",
		"protocol": 1, "platforms": []string{"linux/amd64", "linux/arm64", runtime.GOOS + "/" + runtime.GOARCH},
		"runtime":      map[string]any{"type": "python-venv", "entrypoint": []string{"venv/bin/python"}, "args": []string{"-m", "powercontext_module"}},
		"requires":     map[string]any{"agentteams-service": ">=0.1.0 <1.0.0", "database": "oceanbase", "schema": "mem"},
		"migrations":   map[string]any{"command": []string{"venv/bin/python", "-m", "powercontext_module.migrate"}, "dir": "migrations"},
		"health":       map[string]any{"path": "/healthz", "ready": "/readyz", "timeout_seconds": 30},
		"capabilities": []string{"scope", "retrieval"},
		"routes":       []string{"/internal/v1/mem/*"},
		"files":        []any{map[string]any{"name": "bin/mod", "sha256": hex.EncodeToString(sum[:]), "size": len(content)}},
	}
	raw, _ := json.Marshal(man)
	path := filepath.Join(root, "manifest.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	m, _, err := LoadManifestBytes(path)
	if err != nil {
		t.Fatalf("load v2: %v", err)
	}
	if !m.IsV2() || m.Protocol != 1 || m.Runtime == nil || m.Runtime.Type != "python-venv" {
		t.Fatalf("manifest = %+v", m)
	}
	if err := m.Verify(root); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if m.Digest() == "" || m.Digest() != m.Digest() {
		t.Fatal("digest unstable")
	}
	man["runtime"] = map[string]any{"type": "wasm", "entrypoint": []string{"x"}}
	raw, _ = json.Marshal(man)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadManifestBytes(path); err == nil {
		t.Fatal("invalid runtime accepted")
	}
}
