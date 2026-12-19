package module

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestUpgraderFrozenWindowOrder(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	m := &Manager{Root: filepath.Join(root, "modules")}
	dir, man := writeGateBundle(t, root, "pc", "2.0.0", func(b *BundleManifest) {
		b.Migrations = &ModuleMigrations{Command: []string{"sh", "-c", "echo migrated > migration.txt"}}
	})
	var order []string
	up := NewUpgrader(m)
	up.Lease = func(context.Context) (func(), error) {
		order = append(order, "lease")
		return func() { order = append(order, "release") }, nil
	}
	up.StopWrites = func(stop bool) {
		if stop {
			order = append(order, "stop")
		} else {
			order = append(order, "resume")
		}
	}
	up.Backup = func(context.Context, string, string) error { order = append(order, "backup"); return nil }
	up.Health = func(_ context.Context, _ string, _ string) error { order = append(order, "health"); return nil }
	res, err := up.Update(ctx, dir, man, true)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if !res.Installed || !res.Activated || !res.Migrated {
		t.Fatalf("result = %+v", res)
	}
	want := []string{"lease", "stop", "backup", "health", "resume", "release"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	cur, err := m.Current("pc")
	if err != nil || cur != "2.0.0" {
		t.Fatalf("current = %q %v", cur, err)
	}
	if _, err := os.Stat(filepath.Join(m.versionDir("pc", "2.0.0"), "migration.txt")); err != nil {
		t.Fatalf("migration did not run: %v", err)
	}
}

func TestUpgraderInstallOnlyDoesNotMigrate(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	m := &Manager{Root: filepath.Join(root, "modules")}
	dir, man := writeGateBundle(t, root, "pc", "2.1.0", func(b *BundleManifest) {
		b.Migrations = &ModuleMigrations{Command: []string{"sh", "-c", "echo migrated > migration.txt"}}
	})
	res, err := NewUpgrader(m).Update(ctx, dir, man, false)
	if err != nil || res.Activated {
		t.Fatalf("install-only = %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(m.versionDir("pc", "2.1.0"), "migration.txt")); !os.IsNotExist(err) {
		t.Fatalf("install-only ran migrations: %v", err)
	}
}

func TestUpgraderMigrationFailureResumesWrites(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	m := &Manager{Root: filepath.Join(root, "modules")}
	dir, man := writeGateBundle(t, root, "pc", "2.2.0", func(b *BundleManifest) {
		b.Migrations = &ModuleMigrations{Command: []string{"sh", "-c", "exit 7"}}
	})
	stopped, resumed := false, false
	up := NewUpgrader(m)
	up.StopWrites = func(stop bool) {
		if stop {
			stopped = true
		} else {
			resumed = true
		}
	}
	if _, err := up.Update(ctx, dir, man, true); err == nil {
		t.Fatal("migration failure should fail update")
	}
	if !stopped || !resumed {
		t.Fatalf("stop/resume = %v/%v", stopped, resumed)
	}
	if _, err := m.Current("pc"); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("current must stay unset: %v", err)
	}
}

func TestUpgraderHealthFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	m := &Manager{Root: filepath.Join(root, "modules")}
	d1, m1 := writeGateBundle(t, root, "pc", "3.0.0", nil)
	if _, err := m.Install(ctx, d1, m1); err != nil {
		t.Fatal(err)
	}
	if err := m.Activate(ctx, "pc", "3.0.0", nil); err != nil {
		t.Fatal(err)
	}
	d2, m2 := writeGateBundle(t, root, "pc", "3.1.0", nil)
	up := NewUpgrader(m)
	up.Health = func(context.Context, string, string) error { return errors.New("not ready") }
	if _, err := up.Update(ctx, d2, m2, true); err == nil {
		t.Fatal("health failure should fail update")
	}
	cur, err := m.Current("pc")
	if err != nil || cur != "3.0.0" {
		t.Fatalf("current after rollback = %q %v", cur, err)
	}
}
