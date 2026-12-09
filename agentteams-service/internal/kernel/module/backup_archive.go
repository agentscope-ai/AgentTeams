package module

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ArchiveBackup writes a gzip tar archive of the installed bundle version to
// backupRoot/<module>/<version>-<UTC ns>.tar.gz plus a .sha256 and .json
// sidecar. The backup root is meant to be a deployment-provided object-store
// mount point (rclone/s3fs/sidecar synced); the kernel never talks S3 directly.
func (m *Manager) ArchiveBackup(ctx context.Context, module, version, backupRoot string) (string, error) {
	if m == nil {
		return "", fmt.Errorf("module: manager is not configured")
	}
	if strings.TrimSpace(module) == "" || strings.TrimSpace(version) == "" || strings.TrimSpace(backupRoot) == "" {
		return "", fmt.Errorf("module: archive backup requires module, version and backup root")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	src := m.versionDir(module, version)
	info, err := os.Stat(src)
	if err != nil {
		return "", fmt.Errorf("module: archive %s %s: %w", module, version, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("module: archive %s %s: not a directory", module, version)
	}
	dir := filepath.Join(backupRoot, module)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("module: archive dir: %w", err)
	}
	stamp := m.now().UTC().Format("20060102T150405.000000000Z")
	archive := filepath.Join(dir, version+"-"+stamp+".tar.gz")
	f, err := os.Create(archive)
	if err != nil {
		return "", fmt.Errorf("module: create archive: %w", err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	err = filepath.Walk(src, func(path string, fi os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.Contains(rel, "../") || strings.HasPrefix(rel, "/") {
			return fmt.Errorf("unsafe archive entry %q", rel)
		}
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		hdr.Name = rel
		hdr.ModTime = fi.ModTime().UTC()
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			in, err := os.Open(path)
			if err != nil {
				return err
			}
			defer in.Close()
			if _, err := io.Copy(tw, io.LimitReader(in, 1<<30)); err != nil {
				return err
			}
		}
		return nil
	})
	closeErr := func() error {
		if err := tw.Close(); err != nil {
			return err
		}
		if err := gz.Close(); err != nil {
			return err
		}
		return f.Close()
	}()
	if err != nil {
		_ = closeErr
		return "", fmt.Errorf("module: archive %s %s: %w", module, version, err)
	}
	if err := closeErr; err != nil {
		return "", fmt.Errorf("module: archive close: %w", err)
	}
	raw, err := os.Open(archive)
	if err != nil {
		return "", fmt.Errorf("module: reopen archive: %w", err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, raw); err != nil {
		raw.Close()
		return "", fmt.Errorf("module: hash archive: %w", err)
	}
	raw.Close()
	digest := hex.EncodeToString(h.Sum(nil))
	if err := os.WriteFile(archive+".sha256", []byte(digest+"  "+filepath.Base(archive)+"\n"), 0o644); err != nil {
		return "", fmt.Errorf("module: archive sha sidecar: %w", err)
	}
	meta := map[string]any{
		"module": module, "version": version, "created_at": m.now().UTC().Format("2006-01-02T15:04:05Z"),
		"archive": filepath.Base(archive), "sha256": digest,
	}
	if st, err := os.Stat(archive); err == nil {
		meta["size"] = st.Size()
	}
	metaRaw, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(archive+".json", append(metaRaw, '\n'), 0o644); err != nil {
		return "", fmt.Errorf("module: archive meta: %w", err)
	}
	return archive, nil
}
