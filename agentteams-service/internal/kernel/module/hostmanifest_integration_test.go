package module

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// TestRealBundleHostManifestIntegration runs the W1 release conversion against
// a real MFGraph release directory (unpacked bundle + sha256sums.txt +
// BUILDINFO.txt + tarball). It is skipped unless MFGRAPH_IT_RELEASE_DIR points
// at that directory; CI without the release artifact stays green.
//
//	MFGRAPH_IT_RELEASE_DIR=/release go test -run TestRealBundleHostManifestIntegration -v ./internal/kernel/module/
func TestRealBundleHostManifestIntegration(t *testing.T) {
	release := os.Getenv("MFGRAPH_IT_RELEASE_DIR")
	if release == "" {
		t.Skip("set MFGRAPH_IT_RELEASE_DIR to a module release directory")
	}
	archives, err := filepath.Glob(filepath.Join(release, "mfgraph-*-linux-amd64.tar.zst"))
	if err != nil || len(archives) == 0 {
		t.Fatalf("release %s has no amd64 archive: %v", release, err)
	}
	dir := t.TempDir()
	bundleDir := filepath.Join(dir, "unpack")
	copyBundleTree(t, filepath.Join(release, "unpack"), bundleDir)
	for _, name := range []string{"sha256sums.txt", "BUILDINFO.txt"} {
		copyFileForTest(t, filepath.Join(release, name), filepath.Join(dir, name))
	}
	archive := filepath.Join(dir, filepath.Base(archives[0]))
	copyFileForTest(t, archives[0], archive)
	beforeManifest, err := os.ReadFile(filepath.Join(bundleDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	pub, priv := generateKeypair(t)
	res, err := WriteHostManifest(HostManifestOptions{
		BundleDir: bundleDir, SHA256SumsPath: filepath.Join(dir, "sha256sums.txt"),
		BuildInfoPath: filepath.Join(dir, "BUILDINFO.txt"), ArchivePath: archive,
		Channel: "alpha", PrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("convert real bundle: %v", err)
	}
	if res.Manifest.Module != "mfgraph" || res.Manifest.Version != "0.1.0" || res.Manifest.Channel != "alpha" {
		t.Fatalf("manifest identity = %+v", res.Manifest)
	}
	if len(res.Manifest.Files) < 10 {
		t.Fatalf("files = %d, expected the full unpacked bundle", len(res.Manifest.Files))
	}
	if res.Manifest.Runtime == nil || len(res.Manifest.Runtime.Args) == 0 {
		t.Fatal("runtime not carried over")
	}
	if res.Manifest.Health == nil || res.Manifest.Health.Ready != "/readyz" {
		t.Fatalf("health = %+v", res.Manifest.Health)
	}
	if res.ArchiveSHA256 == "" || res.Manifest.GitCommit == "" {
		t.Fatalf("archive sha / git commit = %q %q", res.ArchiveSHA256, res.Manifest.GitCommit)
	}
	sig, err := os.ReadFile(res.SignaturePath)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(res.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyManifestSignature(pub, raw, string(sig)); err != nil {
		t.Fatalf("bundle.sig: %v", err)
	}
	loaded, _, err := LoadManifestBytes(res.ManifestPath)
	if err != nil {
		t.Fatalf("load generated manifest: %v", err)
	}
	if err := loaded.Verify(bundleDir); err != nil {
		t.Fatalf("generated files[] do not verify against the unpacked bundle: %v", err)
	}
	afterManifest, _ := os.ReadFile(filepath.Join(bundleDir, "manifest.json"))
	if string(beforeManifest) != string(afterManifest) {
		t.Fatal("source manifest.json modified")
	}
	m := &Manager{Root: filepath.Join(dir, "modules"), TrustedKey: pub}
	inst, err := m.Install(context.Background(), bundleDir, res.ManifestPath)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if err := m.Activate(context.Background(), "mfgraph", inst.Version, nil); err != nil {
		t.Fatalf("activate: %v", err)
	}
	cur, _ := m.Current("mfgraph")
	t.Logf("module=%s version=%s channel=%s files=%d digest=%s manifest_sha256=%s archive_sha256=%s commit=%s current=%s installed_path=%s",
		res.Manifest.Module, res.Manifest.Version, res.Manifest.Channel, len(res.Manifest.Files),
		res.Manifest.Digest(), sha256Hex(raw), res.ArchiveSHA256, res.Manifest.GitCommit, cur, inst.Path)
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// copyBundleTree recursively copies src into dst.
func copyBundleTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFileForTestErr(path, target)
	})
	if err != nil {
		t.Fatalf("copy %s: %v", src, err)
	}
}

func copyFileForTest(t *testing.T, src, dst string) {
	t.Helper()
	if err := copyFileForTestErr(src, dst); err != nil {
		t.Fatalf("copy %s -> %s: %v", src, dst, err)
	}
}

func copyFileForTestErr(src, dst string) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, raw, info.Mode().Perm())
}
