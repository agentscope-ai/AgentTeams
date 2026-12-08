package module

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeMigrationBundle installs a fake bundle whose migration command is a
// shell snippet: the test observes which env the command received.
func writeMigrationBundle(t *testing.T, root, version, script string) (*Manager, string, string) {
	t.Helper()
	bundleDir := filepath.Join(root, "bundles", "mfgraph-"+version)
	if err := os.MkdirAll(filepath.Join(bundleDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("payload-" + version)
	if err := os.WriteFile(filepath.Join(bundleDir, "bin", "mfgraph-server"), payload, 0o755); err != nil {
		t.Fatal(err)
	}
	sum, err := FileSHA256(filepath.Join(bundleDir, "bin", "mfgraph-server"))
	if err != nil {
		t.Fatal(err)
	}
	man := BundleManifest{
		Module: "mfgraph", Version: version, Channel: "alpha",
		Files:      []BundleFile{{Name: "bin/mfgraph-server", SHA256: sum, Size: int64(len(payload))}},
		Migrations: &ModuleMigrations{Command: []string{"sh", "-c", script}},
	}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(bundleDir, "host-manifest.json")
	if err := os.WriteFile(manifest, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	m := &Manager{Root: filepath.Join(root, "modules"), KernelVersion: "0.1.0"}
	inst, err := m.Install(context.Background(), bundleDir, manifest)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	return m, inst.Version, inst.Path
}

// TestMigrateVersionInjectsEnv covers W2: the migration command gets the
// module env from Manager.Env, is repeatable via the migration marker, and the
// env is shared with the serve process by construction (same manager hook).
func TestMigrateVersionInjectsEnv(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	script := `if [ -z "$MFGRAPH_DSN" ]; then echo "MFGRAPH_DSN is not set" >&2; exit 2; fi; ` +
		`printf '%s' "$MFGRAPH_DSN" > migrated_dsn.txt; printf '%s' "${MODULE_ID:-}" > migrated_module.txt`
	m, version, dir := writeMigrationBundle(t, root, "0.1.0", script)
	dsn := "mfgraph:dummy@tcp(db.example:2881)/mfgraph?parseTime=true"
	m.Env = func(id string) []string {
		if id != "mfgraph" {
			t.Fatalf("Env called for %q", id)
		}
		return []string{"MFGRAPH_DSN=" + dsn, "MODULE_ID=mfgraph"}
	}
	if err := m.MigrateVersion(ctx, "mfgraph", version); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "migrated_dsn.txt"))
	if err != nil || string(got) != dsn {
		t.Fatalf("MFGRAPH_DSN in child = %q, %v", got, err)
	}
	got, err = os.ReadFile(filepath.Join(dir, "migrated_module.txt"))
	if err != nil || string(got) != "mfgraph" {
		t.Fatalf("MODULE_ID in child = %q, %v", got, err)
	}
	// Repeatable: the digest marker short-circuits a second activation.
	if err := os.WriteFile(filepath.Join(dir, "migrated_dsn.txt"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.MigrateVersion(ctx, "mfgraph", version); err != nil {
		t.Fatalf("migrate retry: %v", err)
	}
	got, _ = os.ReadFile(filepath.Join(dir, "migrated_dsn.txt"))
	if string(got) != "changed" {
		t.Fatalf("migration ran twice: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, ".migrated")); err != nil {
		t.Fatalf("migration marker: %v", err)
	}
}

// TestMigrateVersionMissingEnvFailsClearly covers the W2 failure mode: with no
// module env the command fails, its output is surfaced (the module names the
// variable), and no secret value is invented or leaked.
func TestMigrateVersionMissingEnvFailsClearly(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	script := `if [ -z "$MFGRAPH_DSN" ]; then echo "MFGRAPH_DSN is not set" >&2; exit 2; fi`
	m, version, dir := writeMigrationBundle(t, root, "0.1.0", script)
	err := m.MigrateVersion(ctx, "mfgraph", version)
	if err == nil {
		t.Fatal("missing env must fail the migration")
	}
	if !strings.Contains(err.Error(), "MFGRAPH_DSN is not set") {
		t.Fatalf("error does not name the missing variable: %v", err)
	}
	if strings.Contains(err.Error(), "dummy@tcp") {
		t.Fatalf("error leaks a DSN: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".migrated")); !os.IsNotExist(statErr) {
		t.Fatal("failed migration must not write the marker (retry must be possible)")
	}
	// Supplying the env afterwards makes the same version migratable.
	m.Env = func(string) []string { return []string{"MFGRAPH_DSN=mysql://u:p@tcp/db"} }
	if err := m.MigrateVersion(ctx, "mfgraph", version); err != nil {
		t.Fatalf("migrate after env fix: %v", err)
	}
}

// TestMigrationEnvNilIsEmpty: a Manager without Env passes no added env (the
// pre-MFGraph behavior for every other module).
func TestMigrationEnvNilIsEmpty(t *testing.T) {
	m := &Manager{}
	if got := m.moduleEnv("anything"); got != nil {
		t.Fatalf("nil Env returned %v", got)
	}
}
