package module

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func writeTestBundle(t *testing.T, root, module, version string, files map[string]string) (string, string) {
	t.Helper()
	dir := filepath.Join(root, "bundles", module+"-"+version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := BundleManifest{Module: module, Version: version, Channel: "alpha"}
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		sum, err := FileSHA256(p)
		if err != nil {
			t.Fatal(err)
		}
		m.Files = append(m.Files, BundleFile{Name: name, SHA256: sum, Size: int64(len(body))})
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "bundle.json")
	if err := os.WriteFile(manifest, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, manifest
}

func TestManagerInstallActivateRollback(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	m := &Manager{Root: filepath.Join(root, "modules")}
	leases := 0
	m.Lease = func(context.Context) (func(), error) { leases++; return func() {}, nil }

	dir1, man1 := writeTestBundle(t, root, "powercontext", "1.0.0", map[string]string{"pc.whl": "v1-bytes"})
	if _, err := m.Install(ctx, dir1, man1); err != nil {
		t.Fatalf("install v1: %v", err)
	}
	if cur, err := m.Current("powercontext"); err == nil || cur != "" {
		t.Fatalf("current before activate = %q %v", cur, err)
	}
	healthOK := func(context.Context, string) error { return nil }
	if err := m.Activate(ctx, "powercontext", "1.0.0", healthOK); err != nil {
		t.Fatalf("activate v1: %v", err)
	}
	if cur, err := m.Current("powercontext"); err != nil || cur != "1.0.0" {
		t.Fatalf("current = %q %v", cur, err)
	}

	dir2, man2 := writeTestBundle(t, root, "powercontext", "1.1.0", map[string]string{"pc.whl": "v2-bytes"})
	if _, err := m.Install(ctx, dir2, man2); err != nil {
		t.Fatalf("install v2: %v", err)
	}
	if err := m.Activate(ctx, "powercontext", "1.1.0", func(context.Context, string) error { return errors.New("unhealthy") }); err == nil {
		t.Fatalf("activate v2 should fail health")
	}
	if cur, _ := m.Current("powercontext"); cur != "1.0.0" {
		t.Fatalf("current after failed health = %q", cur)
	}
	if err := m.Activate(ctx, "powercontext", "1.1.0", healthOK); err != nil {
		t.Fatalf("activate v2: %v", err)
	}
	if cur, _ := m.Current("powercontext"); cur != "1.1.0" {
		t.Fatalf("current = %q", cur)
	}
	prev, err := m.Rollback(ctx, "powercontext")
	if err != nil || prev != "1.0.0" {
		t.Fatalf("rollback = %q %v", prev, err)
	}
	if cur, _ := m.Current("powercontext"); cur != "1.0.0" {
		t.Fatalf("current after rollback = %q", cur)
	}
	if leases == 0 {
		t.Fatalf("lease was not acquired")
	}
	list, err := m.List("powercontext")
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %+v %v", list, err)
	}
	found := 0
	for _, v := range list {
		if v.Current {
			found++
			if v.Version != "1.0.0" {
				t.Fatalf("current marked = %q", v.Version)
			}
		}
	}
	if found != 1 {
		t.Fatalf("current marks = %d", found)
	}
}

func TestManagerRejectsDifferentContentAndTamper(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	m := &Manager{Root: filepath.Join(root, "modules")}
	dir, man := writeTestBundle(t, root, "pc", "1.0.0", map[string]string{"a.txt": "one"})
	if _, err := m.Install(ctx, dir, man); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := m.Install(ctx, dir, man); err != nil {
		t.Fatalf("idempotent install: %v", err)
	}
	dir2, man2 := writeTestBundle(t, root, "pc", "1.0.0", map[string]string{"a.txt": "two"})
	if _, err := m.Install(ctx, dir2, man2); err == nil {
		t.Fatalf("different content for same version should fail")
	}
	dir3, man3 := writeTestBundle(t, root, "pc2", "1.0.0", map[string]string{"b.txt": "x"})
	if err := os.WriteFile(filepath.Join(dir3, "b.txt"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Install(ctx, dir3, man3); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("tamper error = %v", err)
	}
}

func TestManagerInstallRealBundle(t *testing.T) {
	dir := os.Getenv("AGENTTEAMS_PC_BUNDLE")
	if dir == "" {
		t.Skip("AGENTTEAMS_PC_BUNDLE not set")
	}
	ctx := context.Background()
	root := t.TempDir()
	m := &Manager{Root: filepath.Join(root, "modules")}
	man := filepath.Join(dir, "powercontext-bundle.json")
	if _, err := m.Install(ctx, dir, man); err != nil {
		t.Fatalf("install real bundle: %v", err)
	}
	ver, err := m.Current("powercontext")
	if err == nil {
		t.Fatalf("current before activate = %q", ver)
	}
	list, err := m.List("powercontext")
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v %v", list, err)
	}
	if err := m.Activate(ctx, "powercontext", list[0].Version, func(context.Context, string) error { return nil }); err != nil {
		t.Fatalf("activate: %v", err)
	}
	cur, err := m.Current("powercontext")
	if err != nil || cur != list[0].Version {
		t.Fatalf("current = %q %v", cur, err)
	}
}

type fakeRecorder struct{ calls []string }

func (f *fakeRecorder) Record(_ context.Context, module, version, status, previous, sha, manifestHash string) error {
	f.calls = append(f.calls, module+" "+version+" "+status+" "+previous)
	return nil
}

func TestManagerRecordsStates(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	rec := &fakeRecorder{}
	m := &Manager{Root: filepath.Join(root, "modules"), Recorder: rec}
	dir1, man1 := writeTestBundle(t, root, "pc", "1.0.0", map[string]string{"a.txt": "one"})
	if _, err := m.Install(ctx, dir1, man1); err != nil {
		t.Fatal(err)
	}
	if err := m.Activate(ctx, "pc", "1.0.0", nil); err != nil {
		t.Fatal(err)
	}
	dir2, man2 := writeTestBundle(t, root, "pc", "1.1.0", map[string]string{"a.txt": "two"})
	if _, err := m.Install(ctx, dir2, man2); err != nil {
		t.Fatal(err)
	}
	if err := m.Activate(ctx, "pc", "1.1.0", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Rollback(ctx, "pc"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"pc 1.0.0 staged ",
		"pc 1.0.0 active ",
		"pc 1.1.0 staged ",
		"pc 1.1.0 active 1.0.0",
		"pc 1.0.0 active 1.1.0",
		"pc 1.1.0 rolled_back 1.0.0",
	}
	if len(rec.calls) != len(want) {
		t.Fatalf("calls = %v", rec.calls)
	}
	for i := range want {
		if rec.calls[i] != want[i] {
			t.Fatalf("call %d = %q, want %q", i, rec.calls[i], want[i])
		}
	}
}

func TestManagerModulesLock(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	m := &Manager{Root: filepath.Join(root, "modules")}
	dir1, man1 := writeTestBundle(t, root, "pc", "1.0.0", map[string]string{"a.txt": "one"})
	if _, err := m.Install(ctx, dir1, man1); err != nil {
		t.Fatal(err)
	}
	if err := m.Activate(ctx, "pc", "1.0.0", nil); err != nil {
		t.Fatal(err)
	}
	dir2, man2 := writeTestBundle(t, root, "pc", "1.1.0", map[string]string{"a.txt": "two"})
	if _, err := m.Install(ctx, dir2, man2); err != nil {
		t.Fatal(err)
	}
	if err := m.Activate(ctx, "pc", "1.1.0", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Rollback(ctx, "pc"); err != nil {
		t.Fatal(err)
	}
	entries, err := m.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %+v", entries)
	}
	active := ""
	for _, e := range entries {
		if e.Active {
			active = e.Version
		}
		if e.SHA256 == "" {
			t.Fatalf("entry without digest: %+v", e)
		}
	}
	if active != "1.0.0" {
		t.Fatalf("active = %q, entries = %+v", active, entries)
	}
}
