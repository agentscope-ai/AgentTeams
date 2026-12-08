package module

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// BackupCurrent copies the installed bundle tree of one module/version into
// backupRoot/<module>/<version>-<UTC timestamp> before activation runs
// migrations (55 §5: an optional backup must happen before any migration or
// symlink switch so a failed activation can be rolled back with the previous
// bytes). It is a logical, local backup of the bundle directory (manifest +
// binary + migrations); the object-store bundle backup stays a deployment
// concern.
func (m *Manager) BackupCurrent(ctx context.Context, module, version, backupRoot string) (string, error) {
	if m == nil {
		return "", fmt.Errorf("module: manager is not configured")
	}
	if strings.TrimSpace(module) == "" || strings.TrimSpace(version) == "" {
		return "", fmt.Errorf("module: backup requires module and version")
	}
	if strings.TrimSpace(backupRoot) == "" {
		return "", fmt.Errorf("module: backup requires a backup root")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	src := m.versionDir(module, version)
	info, err := os.Stat(src)
	if err != nil {
		return "", fmt.Errorf("module: backup %s %s: %w", module, version, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("module: backup %s %s: not a directory", module, version)
	}
	stamp := m.now().UTC().Format("20060102T150405.000000000Z")
	dst := filepath.Join(backupRoot, module, version+"-"+stamp)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return "", fmt.Errorf("module: backup dir: %w", err)
	}
	if err := copyTree(src, dst); err != nil {
		return "", fmt.Errorf("module: backup %s %s: %w", module, version, err)
	}
	return dst, nil
}

// copyTree copies a bundle directory tree without following symlinks (the
// installer only writes regular files/dirs; a symlink encountered here is an
// error rather than an escape).
func copyTree(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.Contains(name, string(os.PathSeparator)) || name == ".." || name == "." {
			return fmt.Errorf("unsafe entry %q", name)
		}
		srcPath, dstPath := filepath.Join(src, name), filepath.Join(dst, name)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case entry.IsDir():
			if err := os.MkdirAll(dstPath, 0o755); err != nil {
				return err
			}
			if err := copyTree(srcPath, dstPath); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyBackupFile(srcPath, dstPath, info.Mode().Perm()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported bundle entry %q (mode %s)", name, info.Mode())
		}
	}
	return nil
}

func copyBackupFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
