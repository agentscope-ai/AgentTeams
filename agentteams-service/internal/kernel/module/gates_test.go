package module

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func writeGateBundle(t *testing.T, root, module, version string, mutate func(*BundleManifest)) (string, string) {
	t.Helper()
	dir := filepath.Join(root, "bundles", module+"-"+version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "payload.bin"), []byte("gate-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err := FileSHA256(filepath.Join(dir, "payload.bin"))
	if err != nil {
		t.Fatal(err)
	}
	m := BundleManifest{Module: module, Version: version, Channel: "alpha", Files: []BundleFile{{Name: "payload.bin", SHA256: sum, Size: int64(len("gate-payload"))}}}
	if mutate != nil {
		mutate(&m)
	}
	raw, _ := json.Marshal(m)
	manifest := filepath.Join(dir, "bundle.json")
	if err := os.WriteFile(manifest, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, manifest
}

func TestConstraintSatisfied(t *testing.T) {
	cases := []struct {
		expr, version string
		want          bool
		wantErr       bool
	}{
		{">=0.1.0 <1.0.0", "0.1.0", true, false},
		{">=0.1.0,<1.0.0", "0.5.2", true, false},
		{">=0.2.0", "0.1.0", false, false},
		{"=0.1.0", "0.1.0", true, false},
		{"0.1.0", "0.1.0", true, false},
		{"<=1.0.0", "1.0.1", false, false},
		{"bogus", "0.1.0", false, true},
	}
	for _, tc := range cases {
		got, err := constraintSatisfied(tc.expr, tc.version)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Fatalf("%q vs %q = %v, %v", tc.expr, tc.version, got, err)
		}
	}
}

func TestManifestGates(t *testing.T) {
	empty := &BundleManifest{}
	if err := empty.CheckPlatform("linux", "amd64"); err != nil {
		t.Fatalf("empty platforms: %v", err)
	}
	linux := &BundleManifest{Platforms: []string{"linux/amd64", "linux/arm64"}}
	if err := linux.CheckPlatform("linux", "amd64"); err != nil {
		t.Fatalf("linux/amd64: %v", err)
	}
	if err := linux.CheckPlatform("darwin", "arm64"); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("darwin should be rejected: %v", err)
	}
	if err := CheckRequires(map[string]string{"agentteams-service": ">=0.1.0 <1.0.0"}, "0.1.0"); err != nil {
		t.Fatalf("requires pass: %v", err)
	}
	if err := CheckRequires(map[string]string{"agentteams-service": ">=0.2.0"}, "0.1.0"); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("requires should be rejected: %v", err)
	}
	alpha := &BundleManifest{Channel: "alpha"}
	if err := alpha.CheckChannel(nil); err != nil {
		t.Fatalf("no allowlist: %v", err)
	}
	if err := alpha.CheckChannel([]string{"stable"}); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("alpha should be rejected: %v", err)
	}
	if err := alpha.CheckChannel([]string{"alpha", "stable"}); err != nil {
		t.Fatalf("allowed alpha: %v", err)
	}
}

func TestInstallGatesAndMigrations(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	m := &Manager{Root: filepath.Join(root, "modules"), KernelVersion: "0.1.0"}
	dir, man := writeGateBundle(t, root, "pc", "1.0.0", func(b *BundleManifest) { b.Platforms = []string{"plan9/mips"} })
	if _, err := m.Install(ctx, dir, man); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("platform gate: %v", err)
	}
	dir, man = writeGateBundle(t, root, "pc", "1.0.1", func(b *BundleManifest) { b.Requires = map[string]string{"agentteams-service": ">=99.0.0"} })
	if _, err := m.Install(ctx, dir, man); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("requires gate: %v", err)
	}
	m.AllowedChannels = []string{"stable"}
	dir, man = writeGateBundle(t, root, "pc", "1.0.2", nil)
	if _, err := m.Install(ctx, dir, man); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("channel gate: %v", err)
	}
	m.AllowedChannels = nil
	// install only stages bytes; migrations run at activation time (55 §5)
	dir, man = writeGateBundle(t, root, "pc", "1.0.3", func(b *BundleManifest) {
		b.Migrations = &ModuleMigrations{Command: []string{"sh", "-c", "echo migrated > migration.txt"}}
	})
	inst, err := m.Install(ctx, dir, man)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := os.Stat(filepath.Join(inst.Path, "migration.txt")); !os.IsNotExist(err) {
		t.Fatalf("install must not run migrations: %v", err)
	}
	if err := m.MigrateVersion(ctx, "pc", "1.0.3"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(inst.Path, "migration.txt"))
	if err != nil || string(raw) != "migrated\n" {
		t.Fatalf("migration marker = %q, %v", raw, err)
	}
	if err := m.MigrateVersion(ctx, "pc", "1.0.3"); err != nil {
		t.Fatalf("migrate retry: %v", err)
	}
	dir, man = writeGateBundle(t, root, "pc", "1.0.4", func(b *BundleManifest) {
		b.Migrations = &ModuleMigrations{Command: []string{"sh", "-c", "exit 3"}}
	})
	inst, err = m.Install(ctx, dir, man)
	if err != nil {
		t.Fatalf("install 1.0.4: %v", err)
	}
	if err := m.MigrateVersion(ctx, "pc", inst.Version); err == nil {
		t.Fatalf("failing migration should abort activation")
	}
}
