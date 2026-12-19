package module

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
)

// ErrNotInstalled marks a missing module or version.
var ErrNotInstalled = errors.New("module: not installed")

// Installed describes one installed module version.
type Installed struct {
	Module      string    `json:"module"`
	Version     string    `json:"version"`
	Path        string    `json:"path"`
	Current     bool      `json:"current"`
	InstalledAt time.Time `json:"installed_at"`
}

// installRecord is the per-version metadata written at install time.
type installRecord struct {
	Manifest    BundleManifest
	InstalledAt time.Time
}

// Manager installs, activates and rolls back module bundles below Root.
//
// Layout: <root>/<module>/<version>/ (verified files + install.json),
// <root>/<module>/current -> <version> (symlink), and
// <root>/<module>/history.json (activation history for rollback).
type Manager struct {
	Root string
	// Lease, when set, is acquired for every mutating operation (the kernel
	// upgrade lease). It must be released by the returned func.
	Lease func(ctx context.Context) (func(), error)
	Now   func() time.Time
	// TrustedKey, when set, requires a valid ed25519 signature over the
	// manifest bytes (bundle.sig next to the manifest) before installing.
	TrustedKey ed25519.PublicKey
	// Recorder, when set, persists install/activate/rollback state to
	// ops.module_versions.
	Recorder Recorder
	// KernelVersion overrides the requires[agentteams-service] target.
	KernelVersion string
	// AllowedChannels enforces the alpha/beta/stable allowlist (empty =
	// all channels allowed).
	AllowedChannels []string
	// Env, when set, returns the per-deployment environment of a module
	// (DSN, module id, tenant, ...). It is appended to the migration command
	// environment in MigrateVersion and is the same value the process spec
	// builder uses, so migration and serve see one configuration. It may
	// contain secrets and must never be logged.
	Env func(module string) []string
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

func (m *Manager) moduleDir(module string) string {
	return filepath.Join(m.Root, module)
}

func (m *Manager) versionDir(module, version string) string {
	return filepath.Join(m.moduleDir(module), version)
}

func (m *Manager) currentLink(module string) string {
	return filepath.Join(m.moduleDir(module), "current")
}

// lock serializes mutating operations with an advisory file lock.
func (m *Manager) lock() (func(), error) {
	if err := os.MkdirAll(m.Root, 0o755); err != nil {
		return nil, fmt.Errorf("module: create root: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(m.Root, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("module: open lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("module: flock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func (m *Manager) withLock(ctx context.Context, fn func() error) error {
	unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if m.Lease != nil {
		release, err := m.Lease(ctx)
		if err != nil {
			return fmt.Errorf("module: acquire lease: %w", err)
		}
		defer release()
	}
	return fn()
}

// Install verifies bundleDir/manifest and copies the listed files into
// <root>/<module>/<version>. Reinstalling the same version is a no-op when the
// recorded manifest matches; a different manifest for the same version fails.
func (m *Manager) Install(ctx context.Context, bundleDir, manifestPath string) (*Installed, error) {
	man, rawManifest, err := LoadManifestBytes(manifestPath)
	if err != nil {
		return nil, err
	}
	if m.TrustedKey != nil {
		sig, err := os.ReadFile(filepath.Join(bundleDir, "bundle.sig"))
		if err != nil {
			return nil, fmt.Errorf("%w: missing bundle.sig", ErrSignature)
		}
		if err := VerifyManifestSignature(m.TrustedKey, rawManifest, string(sig)); err != nil {
			return nil, err
		}
	}
	if err := man.CheckPlatform(runtime.GOOS, runtime.GOARCH); err != nil {
		return nil, err
	}
	kernelVersion := m.KernelVersion
	if kernelVersion == "" {
		kernelVersion = KernelVersion
	}
	if err := CheckRequires(man.Requires, kernelVersion); err != nil {
		return nil, err
	}
	if err := man.CheckChannel(m.AllowedChannels); err != nil {
		return nil, err
	}
	if err := man.Verify(bundleDir); err != nil {
		return nil, err
	}
	var out *Installed
	err = m.withLock(ctx, func() error {
		target := m.versionDir(man.Module, man.Version)
		if rec, err := readInstallRecord(target); err == nil {
			if rec.Manifest.Module == man.Module && rec.Manifest.Version == man.Version && sameFiles(rec.Manifest.Files, man.Files) {
				out = &Installed{Module: man.Module, Version: man.Version, Path: target, InstalledAt: rec.InstalledAt}
				return nil
			}
			return fmt.Errorf("module: %s %s already installed with different content", man.Module, man.Version)
		}
		tmp, err := os.MkdirTemp(m.moduleDir(man.Module), ".tmp-"+man.Version+"-")
		if err != nil {
			if os.IsNotExist(err) {
				if err := os.MkdirAll(m.moduleDir(man.Module), 0o755); err != nil {
					return fmt.Errorf("module: create module dir: %w", err)
				}
				tmp, err = os.MkdirTemp(m.moduleDir(man.Module), ".tmp-"+man.Version+"-")
			}
			if err != nil {
				return fmt.Errorf("module: temp dir: %w", err)
			}
		}
		for _, f := range man.Files {
			if err := copyFile(filepath.Join(bundleDir, f.Name), filepath.Join(tmp, f.Name)); err != nil {
				_ = os.RemoveAll(tmp)
				return fmt.Errorf("module: copy %q: %w", f.Name, err)
			}
		}
		// The bundle format has no per-file mode: the manifest-declared
		// executables (runtime entrypoint, migration command) are made
		// executable here, everything else stays 0644.
		if err := man.ApplyExecutableModes(tmp); err != nil {
			_ = os.RemoveAll(tmp)
			return err
		}
		if err := man.Verify(tmp); err != nil {
			_ = os.RemoveAll(tmp)
			return err
		}
		rec := installRecord{Manifest: *man, InstalledAt: m.now()}
		raw, err := json.Marshal(rec)
		if err != nil {
			_ = os.RemoveAll(tmp)
			return err
		}
		if err := os.WriteFile(filepath.Join(tmp, "install.json"), raw, 0o644); err != nil {
			_ = os.RemoveAll(tmp)
			return fmt.Errorf("module: write install record: %w", err)
		}
		if err := os.Rename(tmp, target); err != nil {
			_ = os.RemoveAll(tmp)
			return fmt.Errorf("module: install %s %s: %w", man.Module, man.Version, err)
		}
		out = &Installed{Module: man.Module, Version: man.Version, Path: target, InstalledAt: rec.InstalledAt}
		if err := m.upsertLock(man.Module, man.Version, man.Digest(), digest(rawManifest), false); err != nil {
			return err
		}
		if m.Recorder != nil {
			if err := m.Recorder.Record(ctx, man.Module, man.Version, "staged", "", digest(rawManifest), digest(rawManifest)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// moduleEnv returns the deployment env for a module; nil is empty.
func (m *Manager) moduleEnv(module string) []string {
	if m == nil || m.Env == nil {
		return nil
	}
	return m.Env(module)
}

// InstalledManifest returns the manifest recorded for one installed version
// directory (the install record written by Install). It does not change the
// active version.
func InstalledManifest(dir string) (*BundleManifest, error) {
	rec, err := readInstallRecord(dir)
	if err != nil {
		return nil, fmt.Errorf("module: read install record %s: %w", dir, err)
	}
	return &rec.Manifest, nil
}

// CurrentManifest returns the manifest and version directory of the active
// version (the <module>/current symlink target), or ErrNotInstalled.
func (m *Manager) CurrentManifest(module string) (*BundleManifest, string, error) {
	cur, err := m.currentVersion(module)
	if err != nil {
		return nil, "", err
	}
	if cur == "" {
		return nil, "", fmt.Errorf("%w: %s has no current version", ErrNotInstalled, module)
	}
	dir := m.versionDir(module, cur)
	man, err := InstalledManifest(dir)
	if err != nil {
		return nil, "", err
	}
	return man, dir, nil
}

// Activate points <module>/current at version. If health is non-nil it runs
// after the switch; a health failure restores the previous link and is
// returned. The switch is atomic (symlink + rename).
// MigrateVersion runs the manifest migration command for an installed version
// at activation time (55 §5: install only stages bytes; migrations run in the
// freeze window). A marker records the manifest digest so a retry after a
// successful migration does not run it twice.
func (m *Manager) MigrateVersion(ctx context.Context, module, version string) error {
	return m.withLock(ctx, func() error {
		dir := m.versionDir(module, version)
		rec, err := readInstallRecord(dir)
		if err != nil {
			return fmt.Errorf("%w: %s %s", ErrNotInstalled, module, version)
		}
		markerPath := filepath.Join(dir, ".migrated")
		if raw, err := os.ReadFile(markerPath); err == nil && strings.TrimSpace(string(raw)) == rec.Manifest.Digest() {
			return nil
		}
		if err := rec.Manifest.RunMigrations(ctx, dir, m.moduleEnv(module)); err != nil {
			return err
		}
		if err := os.WriteFile(markerPath, []byte(rec.Manifest.Digest()), 0o644); err != nil {
			return fmt.Errorf("module: write migration marker: %w", err)
		}
		return nil
	})
}

func (m *Manager) Activate(ctx context.Context, module, version string, health func(context.Context, string) error) error {
	return m.withLock(ctx, func() error {
		target := m.versionDir(module, version)
		if _, err := os.Stat(target); err != nil {
			return fmt.Errorf("%w: %s %s", ErrNotInstalled, module, version)
		}
		prev, _ := m.currentVersion(module)
		if err := m.switchCurrent(module, version); err != nil {
			return err
		}
		if health != nil {
			if err := health(ctx, m.currentLink(module)); err != nil {
				if prev != "" {
					_ = m.switchCurrent(module, prev)
				} else {
					_ = os.Remove(m.currentLink(module))
				}
				return fmt.Errorf("module: health check failed, rolled back: %w", err)
			}
		}
		_ = m.appendHistory(module, version)
		if err := m.upsertLock(module, version, "", "", true); err != nil {
			return err
		}
		if m.Recorder != nil {
			if err := m.Recorder.Record(ctx, module, version, "active", prev, "", ""); err != nil {
				return err
			}
		}
		return nil
	})
}

// Rollback switches current to the previous activation recorded in history.
// The caller decides whether to health-check the rolled-back version.
func (m *Manager) Rollback(ctx context.Context, module string) (string, error) {
	var target string
	err := m.withLock(ctx, func() error {
		hist, err := m.readHistory(module)
		if err != nil {
			return err
		}
		cur, _ := m.currentVersion(module)
		for i := len(hist) - 1; i >= 0; i-- {
			if hist[i] != cur {
				target = hist[i]
				break
			}
		}
		if target == "" {
			return fmt.Errorf("%w: no previous version for %s", ErrNotInstalled, module)
		}
		if _, err := os.Stat(m.versionDir(module, target)); err != nil {
			return fmt.Errorf("%w: %s %s", ErrNotInstalled, module, target)
		}
		if err := m.switchCurrent(module, target); err != nil {
			return err
		}
		if err := m.appendHistory(module, target); err != nil {
			return err
		}
		if err := m.upsertLock(module, target, "", "", true); err != nil {
			return err
		}
		if m.Recorder != nil {
			if err := m.Recorder.Record(ctx, module, target, "active", cur, "", ""); err != nil {
				return err
			}
			if err := m.Recorder.Record(ctx, module, cur, "rolled_back", target, "", ""); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return target, nil
}

// List returns the installed versions of one module (newest first).
func (m *Manager) List(module string) ([]Installed, error) {
	entries, err := os.ReadDir(m.moduleDir(module))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("module: list %s: %w", module, err)
	}
	cur, _ := m.currentVersion(module)
	out := make([]Installed, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		rec, err := readInstallRecord(m.versionDir(module, e.Name()))
		if err != nil {
			continue
		}
		out = append(out, Installed{Module: module, Version: e.Name(), Path: m.versionDir(module, e.Name()), Current: e.Name() == cur, InstalledAt: rec.InstalledAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].InstalledAt.After(out[j].InstalledAt) })
	return out, nil
}

// Current returns the active version of a module.
func (m *Manager) Current(module string) (string, error) {
	cur, err := m.currentVersion(module)
	if err != nil {
		return "", err
	}
	if cur == "" {
		return "", fmt.Errorf("%w: %s has no current version", ErrNotInstalled, module)
	}
	return cur, nil
}

func (m *Manager) currentVersion(module string) (string, error) {
	target, err := os.Readlink(m.currentLink(module))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return filepath.Base(target), nil
}

func (m *Manager) switchCurrent(module, version string) error {
	link := m.currentLink(module)
	tmp := link + ".tmp"
	_ = os.Remove(tmp)
	if err := os.Symlink(version, tmp); err != nil {
		return fmt.Errorf("module: symlink: %w", err)
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("module: switch current: %w", err)
	}
	return nil
}

func (m *Manager) historyPath(module string) string {
	return filepath.Join(m.moduleDir(module), "history.json")
}

func (m *Manager) readHistory(module string) ([]string, error) {
	raw, err := os.ReadFile(m.historyPath(module))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var hist []string
	if err := json.Unmarshal(raw, &hist); err != nil {
		return nil, fmt.Errorf("module: parse history: %w", err)
	}
	return hist, nil
}

func (m *Manager) appendHistory(module, version string) error {
	hist, err := m.readHistory(module)
	if err != nil {
		return err
	}
	if len(hist) == 0 || hist[len(hist)-1] != version {
		hist = append(hist, version)
	}
	raw, err := json.Marshal(hist)
	if err != nil {
		return err
	}
	if err := os.WriteFile(m.historyPath(module), raw, 0o644); err != nil {
		return fmt.Errorf("module: write history: %w", err)
	}
	return nil
}

func readInstallRecord(dir string) (*installRecord, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "install.json"))
	if err != nil {
		return nil, err
	}
	var rec installRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func sameFiles(a, b []BundleFile) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]string{}
	for _, f := range a {
		seen[f.Name] = strings.ToLower(f.SHA256)
	}
	for _, f := range b {
		if seen[f.Name] != strings.ToLower(f.SHA256) {
			return false
		}
	}
	return true
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
