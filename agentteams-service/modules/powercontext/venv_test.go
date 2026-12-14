package powercontext

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeVenvArchive(t *testing.T, dir string, entries map[string]string) {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, VenvArchiveName))
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, content := range entries {
		hdr := &tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureVenvExtractsAndRewritesShebang(t *testing.T) {
	dir := t.TempDir()
	script := "#!/old/path/pc-venv/bin/python\nprint('ok')\n"
	writeVenvArchive(t, dir, map[string]string{
		"venv/bin/python":       "#!/bin/sh\nexit 0\n",
		"venv/bin/powercontext": script,
	})
	python, err := EnsureVenv(dir, "/host/python")
	if err != nil {
		t.Fatalf("ensure venv: %v", err)
	}
	want := filepath.Join(dir, "venv", "bin", "python")
	if python != want {
		t.Fatalf("python = %q want %q", python, want)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "venv", "bin", "powercontext"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	if !strings.HasPrefix(got, "#!"+want) {
		t.Fatalf("shebang not rewritten: %q want prefix %q", got, "#!/"+want)
	}
	if !strings.Contains(got, "print('ok')") {
		t.Fatalf("script body lost: %q", got)
	}
}

func TestEnsureVenvFallsBackWhenNoArchive(t *testing.T) {
	python, err := EnsureVenv(t.TempDir(), "/host/python")
	if err != nil || python != "/host/python" {
		t.Fatalf("fallback = %q %v", python, err)
	}
}
