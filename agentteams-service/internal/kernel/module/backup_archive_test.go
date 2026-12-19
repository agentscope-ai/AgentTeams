package module

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestArchiveBackup(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 15, 21, 0, 0, 0, time.UTC)
	m := &Manager{Root: root, Now: func() time.Time { return now }}
	versionDir := m.versionDir("powercontext", "9.9.9")
	if err := os.MkdirAll(filepath.Join(versionDir, "venv", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(versionDir, "adapter.py"), []byte("print('pc')"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(versionDir, "venv", "bin", "python"), []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	backupRoot := filepath.Join(root, "objectstore-mount")
	archive, err := m.ArchiveBackup(context.Background(), "powercontext", "9.9.9", backupRoot)
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	raw, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	gz, err := gzip.NewReader(raw)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	seen := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		seen[hdr.Name] = string(data)
	}
	if seen["adapter.py"] != "print('pc')" || seen["venv/bin/python"] != "binary" {
		t.Fatalf("entries = %#v", seen)
	}
	sha, err := os.ReadFile(archive + ".sha256")
	if err != nil || len(sha) == 0 {
		t.Fatalf("sha sidecar: %v %q", err, sha)
	}
	metaRaw, err := os.ReadFile(archive + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		t.Fatal(err)
	}
	if meta["module"] != "powercontext" || meta["version"] != "9.9.9" || meta["sha256"] == "" {
		t.Fatalf("meta = %#v", meta)
	}
	if _, err := m.ArchiveBackup(context.Background(), "missing", "1.0.0", backupRoot); err == nil {
		t.Fatal("missing bundle archive must fail")
	}
}
