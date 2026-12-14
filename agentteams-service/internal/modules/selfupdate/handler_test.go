package selfupdate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
)

func writeBundle(t *testing.T, root, version, content string) (string, string) {
	t.Helper()
	dir := filepath.Join(root, "src-"+version)
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "mod"), []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	man := module.BundleManifest{Module: "powercontext", Version: version, Channel: "alpha", Files: []module.BundleFile{{Name: "bin/mod", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(content))}}}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "powercontext-bundle.json")
	if err := os.WriteFile(manifest, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, manifest
}

func newTestServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	root := t.TempDir()
	mgr := &module.Manager{Root: filepath.Join(root, "modules")}
	h := &Handler{Manager: mgr}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/v1/self/update", h.Update)
	mux.HandleFunc("GET /internal/v1/self/modules", h.Modules)
	mux.HandleFunc("POST /internal/v1/self/rollback", h.Rollback)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts, root
}

func doJSON(t *testing.T, ts *httptest.Server, method, path string, body any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, ts.URL+path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestUpdateActivateRollback(t *testing.T) {
	ts, root := newTestServer(t)
	dir1, man1 := writeBundle(t, root, "1.5.2", "one")
	code, body := doJSON(t, ts, http.MethodPost, "/internal/v1/self/update", map[string]any{"bundle_dir": dir1, "manifest_path": man1, "activate": true})
	if code != http.StatusOK || body["activated"] != true {
		t.Fatalf("update = %d %v", code, body)
	}
	code, body = doJSON(t, ts, http.MethodGet, "/internal/v1/self/modules?module=powercontext", nil)
	if code != http.StatusOK || body["current"] != "1.5.2" {
		t.Fatalf("modules = %d %v", code, body)
	}
	dir2, man2 := writeBundle(t, root, "1.6.0", "two")
	if code, body = doJSON(t, ts, http.MethodPost, "/internal/v1/self/update", map[string]any{"bundle_dir": dir2, "manifest_path": man2, "activate": true}); code != http.StatusOK {
		t.Fatalf("update2 = %d %v", code, body)
	}
	code, body = doJSON(t, ts, http.MethodPost, "/internal/v1/self/rollback", map[string]any{"module": "powercontext"})
	if code != http.StatusOK || body["current"] != "1.5.2" {
		t.Fatalf("rollback = %d %v", code, body)
	}
	badDir, badMan := writeBundle(t, root, "1.7.0", "three")
	if err := os.WriteFile(filepath.Join(badDir, "bin", "mod"), []byte("tampered"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, body = doJSON(t, ts, http.MethodPost, "/internal/v1/self/update", map[string]any{"bundle_dir": badDir, "manifest_path": badMan}); code != http.StatusBadRequest {
		t.Fatalf("tampered = %d %v", code, body)
	}
}

func TestUpdateSignatureRequired(t *testing.T) {
	root := t.TempDir()
	pub, priv, err := module.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	keyDir := filepath.Join(root, "keys")
	if err := module.WriteKeypair(keyDir, pub, priv); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("one"))
	dir, man := writeBundle(t, root, "2.0.0", "one")
	_ = sum
	raw, _ := os.ReadFile(man)
	if err := os.WriteFile(filepath.Join(dir, "bundle.sig"), []byte(module.SignManifest(priv, raw)), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := &module.Manager{Root: filepath.Join(root, "modules"), TrustedKey: pub}
	h := &Handler{Manager: mgr}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/v1/self/update", h.Update)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	code, body := doJSON(t, ts, http.MethodPost, "/internal/v1/self/update", map[string]any{"bundle_dir": dir, "manifest_path": man, "activate": true})
	if code != http.StatusOK {
		t.Fatalf("signed update = %d %v", code, body)
	}
	dir2, man2 := writeBundle(t, root, "2.1.0", "two")
	if code, body = doJSON(t, ts, http.MethodPost, "/internal/v1/self/update", map[string]any{"bundle_dir": dir2, "manifest_path": man2}); code != http.StatusBadRequest {
		t.Fatalf("unsigned = %d %v", code, body)
	}
}
