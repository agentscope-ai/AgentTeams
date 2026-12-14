package module

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBackupCurrentCopiesBundle(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 15, 17, 30, 0, 0, time.UTC)
	m := &Manager{Root: root, Now: func() time.Time { return now }}
	versionDir := m.versionDir("taskforge", "0.1.2-alpha.6")
	if err := os.MkdirAll(filepath.Join(versionDir, "migrations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(versionDir, "manifest.json"), []byte(`{"module":"taskforge"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(versionDir, "migrations", "0001.sql"), []byte("SELECT 1;"), 0o600); err != nil {
		t.Fatal(err)
	}
	backupRoot := filepath.Join(root, "backups")
	dst, err := m.BackupCurrent(context.Background(), "taskforge", "0.1.2-alpha.6", backupRoot)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if !strings.HasPrefix(dst, backupRoot) || !strings.Contains(dst, "0.1.2-alpha.6-20261115T173000") {
		t.Fatalf("backup dir = %s", dst)
	}
	manifest, err := os.ReadFile(filepath.Join(dst, "manifest.json"))
	if err != nil || string(manifest) != `{"module":"taskforge"}` {
		t.Fatalf("manifest = %q err=%v", manifest, err)
	}
	mig, err := os.ReadFile(filepath.Join(dst, "migrations", "0001.sql"))
	if err != nil || string(mig) != "SELECT 1;" {
		t.Fatalf("migration = %q err=%v", mig, err)
	}
	now = now.Add(time.Second)
	dst2, err := m.BackupCurrent(context.Background(), "taskforge", "0.1.2-alpha.6", backupRoot)
	if err != nil || dst2 == dst {
		t.Fatalf("second backup = %s/%s err=%v", dst, dst2, err)
	}
}

func TestBackupCurrentRejectsMissingBundle(t *testing.T) {
	m := &Manager{Root: t.TempDir()}
	if _, err := m.BackupCurrent(context.Background(), "taskforge", "9.9.9", filepath.Join(t.TempDir(), "backups")); err == nil {
		t.Fatal("missing bundle must fail")
	}
}
