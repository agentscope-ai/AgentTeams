package powercontext

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// VenvArchiveName is the bundle file that carries the self-contained Python
// virtualenv as a gzip tar (entries rooted at "venv/").
const VenvArchiveName = "venv.tar.gz"

// EnsureVenv materialises the bundle venv on first activation: when
// <dir>/venv/bin/python already exists it is returned; otherwise
// <dir>/venv.tar.gz is safely extracted and the venv bin shebangs are
// rewritten to the new interpreter so the bundle is relocatable (the source
// venv path no longer has to exist on the target host).
func EnsureVenv(dir, fallbackPython string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return fallbackPython, nil
	}
	venvDir := filepath.Join(dir, "venv")
	python := filepath.Join(venvDir, "bin", "python")
	if st, err := os.Stat(python); err == nil && !st.IsDir() {
		return python, rewriteShebangs(venvDir, python)
	}
	archive := filepath.Join(dir, VenvArchiveName)
	f, err := os.Open(archive)
	if err != nil {
		if os.IsNotExist(err) {
			// Legacy bundles use the host-installed venv (fallbackPython).
			return fallbackPython, nil
		}
		return "", fmt.Errorf("powercontext: open venv archive: %w", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("powercontext: venv archive: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	root := filepath.Clean(dir)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", fmt.Errorf("powercontext: venv dir: %w", err)
	}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("powercontext: venv entry: %w", err)
		}
		name := hdr.Name
		if name == "" {
			continue
		}
		clean := filepath.Clean(name)
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
			return "", fmt.Errorf("powercontext: unsafe venv entry %q", name)
		}
		target := filepath.Join(root, clean)
		if !strings.HasPrefix(target, root+string(filepath.Separator)) && target != root {
			return "", fmt.Errorf("powercontext: venv entry escapes root %q", name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(hdr.Mode)|0o700); err != nil {
				return "", fmt.Errorf("powercontext: venv mkdir %q: %w", clean, err)
			}
		case tar.TypeSymlink:
			link := hdr.Linkname
			if filepath.IsAbs(link) || strings.HasPrefix(filepath.Clean(link), "../") {
				return "", fmt.Errorf("powercontext: unsafe venv symlink %q -> %q", clean, link)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", err
			}
			_ = os.Remove(target)
			if err := os.Symlink(link, target); err != nil {
				return "", fmt.Errorf("powercontext: venv symlink %q: %w", clean, err)
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode)&0o777)
			if err != nil {
				return "", fmt.Errorf("powercontext: venv file %q: %w", clean, err)
			}
			if _, err := io.Copy(out, io.LimitReader(tr, 1<<31)); err != nil {
				out.Close()
				return "", fmt.Errorf("powercontext: venv copy %q: %w", clean, err)
			}
			if err := out.Close(); err != nil {
				return "", err
			}
		case tar.TypeLink:
			if filepath.IsAbs(hdr.Linkname) || strings.HasPrefix(filepath.Clean(hdr.Linkname), "../") {
				return "", fmt.Errorf("powercontext: unsafe venv hardlink %q", name)
			}
			if err := os.Link(filepath.Join(root, filepath.Clean(hdr.Linkname)), target); err != nil {
				return "", fmt.Errorf("powercontext: venv hardlink %q: %w", clean, err)
			}
		}
	}
	if err := rewriteShebangs(venvDir, python); err != nil {
		return "", err
	}
	return python, nil
}

// rewriteShebangs points venv scripts at the relocated interpreter. Scripts
// whose shebang names another interpreter (e.g. /usr/bin/env) are untouched.
func rewriteShebangs(venvDir, python string) error {
	binDir := filepath.Join(venvDir, "bin")
	entries, err := os.ReadDir(binDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("powercontext: venv bin: %w", err)
	}
	shebang := "#!" + python
	for _, e := range entries {
		p := filepath.Join(binDir, e.Name())
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() || st.Size() > 1<<20 {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil || len(raw) < 2 || raw[0] != '#' || raw[1] != '!' {
			continue
		}
		nl := strings.IndexByte(string(raw), '\n')
		if nl < 0 {
			continue
		}
		line := string(raw[:nl])
		if !strings.Contains(line, "python") {
			continue
		}
		updated := shebang + "\n" + string(raw[nl+1:])
		if updated == string(raw) {
			continue
		}
		if err := os.WriteFile(p, []byte(updated), st.Mode()); err != nil {
			return fmt.Errorf("powercontext: rewrite shebang %q: %w", e.Name(), err)
		}
	}
	return nil
}
