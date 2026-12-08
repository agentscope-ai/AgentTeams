package module

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// releaseFixture writes a synthetic module release:
//
//	<root>/release/unpack/...                 unpacked bundle (source manifest)
//	<root>/release/mfgraph-<v>-linux-amd64.tar.zst
//	<root>/release/sha256sums.txt             amd64 (present) + arm64 (absent)
//	<root>/release/BUILDINFO.txt
//
// It mirrors the MFGraph release layout (hashing the archive, not the unpacked
// files) so the conversion path under test is the real one.
type releaseFixture struct {
	bundleDir   string
	sumsPath    string
	buildInfo   string
	archivePath string
	archiveSHA  string
	sourceFiles map[string]string
}

func writeReleaseFixture(t *testing.T, root, version string) *releaseFixture {
	t.Helper()
	release := filepath.Join(root, "release")
	bundleDir := filepath.Join(release, "unpack")
	files := map[string]string{
		"manifest.json":                   "", // written below
		"BUILDINFO":                       "",
		"LICENSE":                         "license-text\n",
		"NOTICE":                          "notice\n",
		"bin/mfgraph-server":              "fake-binary-bytes",
		"docs/events.md":                  "# Events\nmfgraph.workspace_created\n",
		"etc/module.env":                  "MFGRAPH_MODE=module\nMFGRAPH_KERNEL_MIGRATIONS=false\n",
		"migrations/0001_a.sql":           "CREATE TABLE a (id BIGINT);\n",
		"migrations/0009_actor_types.sql": "ALTER TABLE a ADD COLUMN t VARCHAR(16);\n",
	}
	src := map[string]any{
		"id": "mfgraph", "version": version, "protocol": 1,
		"platforms": []string{"linux/amd64", "linux/arm64", runtime.GOOS + "/" + runtime.GOARCH},
		"runtime": map[string]any{
			"type": "binary", "entrypoint": []string{"bin/mfgraph-server"},
			"args": []string{"serve", "--config", "etc/module.env", "--socket", "{socket}"},
		},
		"requires": map[string]any{"agentteams-service": ">=0.1.0 <1.0.0", "database": "mysql", "schema": "mfgraph"},
		"migrations": map[string]any{
			"command": []string{"bin/mfgraph-server", "--config", "etc/module.env", "migrate"},
			"dir":     "migrations",
		},
		"health":       map[string]any{"path": "/healthz", "ready": "/readyz", "timeout_seconds": 30},
		"capabilities": []string{"versioned-workspace", "snapshot", "branch", "diff", "restore"},
		"routes":       []string{"/internal/v1/mfgraph/*"},
		"sha256":       "", "signature": "",
	}
	rawSrc, err := json.MarshalIndent(src, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	rawSrc = append(rawSrc, '\n')
	files["manifest.json"] = string(rawSrc)
	buildInfo := "module=mfgraph\nversion=" + version + "\ncommit=aad5f73f2fe19dbe0d26dbf3f626758bec3b349e\ngo=go1.26.1\nsource_date_epoch=1794787200\n"
	files["BUILDINFO"] = buildInfo
	for name, body := range files {
		full := filepath.Join(bundleDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(0o644)
		if name == "bin/mfgraph-server" {
			mode = 0o755
		}
		if err := os.WriteFile(full, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(release, "mfgraph-"+version+"-linux-amd64.tar.zst")
	if err := os.WriteFile(archive, []byte("fake-zstd-tarball"), 0o644); err != nil {
		t.Fatal(err)
	}
	archiveSHA, err := FileSHA256(archive)
	if err != nil {
		t.Fatal(err)
	}
	armSHA := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	sums := archiveSHA + "  " + filepath.Base(archive) + "\n" + armSHA + "  mfgraph-" + version + "-linux-arm64.tar.zst\n"
	sumsPath := filepath.Join(release, "sha256sums.txt")
	if err := os.WriteFile(sumsPath, []byte(sums), 0o644); err != nil {
		t.Fatal(err)
	}
	buildInfoPath := filepath.Join(release, "BUILDINFO.txt")
	if err := os.WriteFile(buildInfoPath, []byte(buildInfo), 0o644); err != nil {
		t.Fatal(err)
	}
	return &releaseFixture{bundleDir: bundleDir, sumsPath: sumsPath, buildInfo: buildInfoPath, archivePath: archive, archiveSHA: archiveSHA, sourceFiles: files}
}

func (f *releaseFixture) options(t *testing.T, priv ed25519.PrivateKey) HostManifestOptions {
	t.Helper()
	return HostManifestOptions{
		BundleDir: f.bundleDir, SHA256SumsPath: f.sumsPath, BuildInfoPath: f.buildInfo,
		ArchivePath: f.archivePath, Channel: "alpha", PrivateKey: priv,
	}
}

func generateKeypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

// TestHostManifestConversion covers the W1 exit: files[] generated from the
// unpacked bytes (including the source manifest), channel/module names set,
// bundle.sig valid, the source bundle untouched, and Manager.Install
// accepting the result.
func TestHostManifestConversion(t *testing.T) {
	root := t.TempDir()
	fx := writeReleaseFixture(t, root, "0.1.0")
	pub, priv := generateKeypair(t)
	beforeManifest, err := os.ReadFile(filepath.Join(fx.bundleDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	beforeArchive, err := os.ReadFile(fx.archivePath)
	if err != nil {
		t.Fatal(err)
	}
	res, err := WriteHostManifest(fx.options(t, priv))
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if res.Manifest.Module != "mfgraph" || res.Manifest.Version != "0.1.0" || res.Manifest.Channel != "alpha" {
		t.Fatalf("identity = %s %s %s", res.Manifest.Module, res.Manifest.Version, res.Manifest.Channel)
	}
	if res.Manifest.Runtime == nil || len(res.Manifest.Runtime.Entrypoint) == 0 {
		t.Fatal("runtime not copied")
	}
	if res.Manifest.Health == nil || res.Manifest.Health.Ready != "/readyz" || res.Manifest.Health.TimeoutSeconds != 30 {
		t.Fatalf("health not copied: %+v", res.Manifest.Health)
	}
	if len(res.Manifest.Capabilities) != 5 || len(res.Manifest.Routes) != 1 {
		t.Fatalf("capabilities/routes not copied: %v %v", res.Manifest.Capabilities, res.Manifest.Routes)
	}
	if res.Manifest.GitCommit != "aad5f73f2fe19dbe0d26dbf3f626758bec3b349e" || res.Manifest.BuiltAt == "" {
		t.Fatalf("git_commit/built_at = %q %q", res.Manifest.GitCommit, res.Manifest.BuiltAt)
	}
	if res.ArchiveSHA256 != fx.archiveSHA || res.Manifest.SHA256 != fx.archiveSHA {
		t.Fatalf("archive sha = %q / info %q, want %q", res.ArchiveSHA256, res.Manifest.SHA256, fx.archiveSHA)
	}
	if len(res.VerifiedSums) != 1 || res.VerifiedSums[0] != filepath.Base(fx.archivePath) {
		t.Fatalf("verified sums = %v", res.VerifiedSums)
	}
	if len(res.UnverifiedSums) != 1 {
		t.Fatalf("unverified sums = %v (other arch expected)", res.UnverifiedSums)
	}
	// files[]: every hashed, including the source manifest, no host artifacts.
	names := map[string]bool{}
	for _, f := range res.Manifest.Files {
		names[f.Name] = true
		if f.Size <= 0 && f.Name != "manifest.json" {
			t.Fatalf("file %q size = %d", f.Name, f.Size)
		}
		wantPath := filepath.Join(fx.bundleDir, filepath.FromSlash(f.Name))
		got, err := FileSHA256(wantPath)
		if err != nil {
			t.Fatalf("hash %q: %v", f.Name, err)
		}
		if got != f.SHA256 {
			t.Fatalf("file %q sha = %q want %q", f.Name, f.SHA256, got)
		}
	}
	if !names["manifest.json"] || !names["bin/mfgraph-server"] || !names["BUILDINFO"] {
		t.Fatalf("files missing required entries: %v", names)
	}
	if names[HostManifestName] || names[BundleSignatureName] {
		t.Fatalf("host artifacts must not be in files[]: %v", names)
	}
	// The manifest file loads through the normal loader, and the signature
	// verifies over exactly the written bytes.
	loaded, raw, err := LoadManifestBytes(res.ManifestPath)
	if err != nil {
		t.Fatalf("load host manifest: %v", err)
	}
	if loaded.Digest() != res.Manifest.Digest() {
		t.Fatalf("digest mismatch")
	}
	sig, err := os.ReadFile(res.SignaturePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyManifestSignature(pub, raw, string(sig)); err != nil {
		t.Fatalf("signature: %v", err)
	}
	// The source bundle bytes are untouched.
	afterManifest, _ := os.ReadFile(filepath.Join(fx.bundleDir, "manifest.json"))
	if string(afterManifest) != string(beforeManifest) {
		t.Fatal("source manifest.json was modified")
	}
	afterArchive, _ := os.ReadFile(fx.archivePath)
	if string(afterArchive) != string(beforeArchive) {
		t.Fatal("release archive was modified")
	}
	// Manager.Install accepts the signed host manifest.
	m := &Manager{Root: filepath.Join(root, "modules"), TrustedKey: pub}
	inst, err := m.Install(context.Background(), fx.bundleDir, res.ManifestPath)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if inst.Version != "0.1.0" {
		t.Fatalf("installed version = %q", inst.Version)
	}
	if _, err := os.Stat(filepath.Join(inst.Path, HostManifestName)); !os.IsNotExist(err) {
		t.Fatal("host-manifest.json must not be installed as a bundle file")
	}
	if _, err := os.Stat(filepath.Join(inst.Path, BundleSignatureName)); !os.IsNotExist(err) {
		t.Fatal("bundle.sig must not be installed as a bundle file")
	}
	// The declared runtime entrypoint is executable in the installed tree even
	// though the bundle format has no per-file mode bit.
	info, err := os.Stat(filepath.Join(inst.Path, "bin", "mfgraph-server"))
	if err != nil {
		t.Fatalf("installed entrypoint: %v", err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("installed entrypoint mode = %o, want executable", info.Mode().Perm())
	}
	if err := m.Activate(context.Background(), "mfgraph", "0.1.0", nil); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if cur, err := m.Current("mfgraph"); err != nil || cur != "0.1.0" {
		t.Fatalf("current = %q %v", cur, err)
	}
	man, dir, err := m.CurrentManifest("mfgraph")
	if err != nil || man.Version != "0.1.0" || dir == "" {
		t.Fatalf("current manifest = %+v %q %v", man, dir, err)
	}
}

// TestHostManifestReproducible: the same inputs yield byte-identical host
// manifests (the release pipeline can compare hashes).
func TestHostManifestReproducible(t *testing.T) {
	root := t.TempDir()
	fx := writeReleaseFixture(t, root, "0.1.0")
	_, priv := generateKeypair(t)
	first, err := WriteHostManifest(fx.options(t, priv))
	if err != nil {
		t.Fatal(err)
	}
	firstRaw := append([]byte(nil), first.Raw...)
	second, err := WriteHostManifest(fx.options(t, priv))
	if err != nil {
		t.Fatal(err)
	}
	if string(firstRaw) != string(second.Raw) {
		t.Fatal("host manifest is not reproducible")
	}
}

func TestHostManifestUnsignedAndOutputDir(t *testing.T) {
	root := t.TempDir()
	fx := writeReleaseFixture(t, root, "0.1.0")
	outDir := filepath.Join(root, "converted")
	opts := fx.options(t, nil)
	opts.OutputDir = outDir
	res, err := WriteHostManifest(opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.SignaturePath != "" {
		t.Fatalf("unsigned conversion wrote a signature: %q", res.SignaturePath)
	}
	if filepath.Dir(res.ManifestPath) != outDir {
		t.Fatalf("manifest path = %q, want under %q", res.ManifestPath, outDir)
	}
	// Without a trusted key the loader accepts the unsigned bundle.
	m := &Manager{Root: filepath.Join(root, "modules")}
	if _, err := m.Install(context.Background(), fx.bundleDir, res.ManifestPath); err != nil {
		t.Fatalf("install unsigned: %v", err)
	}
	// With a trusted key the missing bundle.sig must be rejected.
	m2 := &Manager{Root: filepath.Join(root, "modules2"), TrustedKey: mustPub(t)}
	if _, err := m2.Install(context.Background(), fx.bundleDir, res.ManifestPath); !errors.Is(err, ErrSignature) {
		t.Fatalf("missing signature error = %v", err)
	}
}

func mustPub(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pub, _ := generateKeypair(t)
	return pub
}

func TestHostManifestRejectsBadSumsAndBuildInfo(t *testing.T) {
	root := t.TempDir()
	fx := writeReleaseFixture(t, root, "0.1.0")
	// Corrupted sha256sums.txt must fail the release gate.
	bad := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef  " + filepath.Base(fx.archivePath) + "\n"
	if err := os.WriteFile(fx.sumsPath, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildHostManifest(fx.options(t, nil)); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("bad sums error = %v", err)
	}
	// BUILDINFO version drift must fail.
	fx2 := writeReleaseFixture(t, t.TempDir(), "0.1.0")
	drift := strings.ReplaceAll(fx2.buildInfo, "version=0.1.0", "version=0.1.1")
	if err := os.WriteFile(fx2.buildInfo, []byte(drift), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildHostManifest(fx2.options(t, nil)); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("buildinfo drift error = %v", err)
	}
	// A tampered bundle file is caught by the installer's Verify.
	fx3 := writeReleaseFixture(t, t.TempDir(), "0.1.0")
	res, err := WriteHostManifest(fx3.options(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	tampered := filepath.Join(fx3.bundleDir, "etc", "module.env")
	if err := os.WriteFile(tampered, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := &Manager{Root: filepath.Join(root, "modules3")}
	if _, err := m.Install(context.Background(), fx3.bundleDir, res.ManifestPath); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("tampered install error = %v", err)
	}
}

func TestParseSHA256SumsAndBuildInfo(t *testing.T) {
	sum := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	entries, err := ParseSHA256Sums([]byte("# comment\n\n" + sum + "  a.tar.zst\n" + sum + " *b.tar.zst\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Name != "a.tar.zst" || entries[1].Name != "b.tar.zst" {
		t.Fatalf("entries = %+v", entries)
	}
	if _, err := ParseSHA256Sums([]byte("not-a-digest  file\n")); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("malformed sums error = %v", err)
	}
	bi, err := ParseBuildInfo([]byte("module=mfgraph\nversion=0.1.0\ncommit=abc\n"))
	if err != nil || bi.Module != "mfgraph" || bi.Commit != "abc" {
		t.Fatalf("buildinfo = %+v %v", bi, err)
	}
	if _, err := ParseBuildInfo([]byte("module=mfgraph\n")); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("incomplete buildinfo error = %v", err)
	}
	if _, err := ParseBuildInfo([]byte("module=mfgraph\nversion=1\nmodule=x\n")); !errors.Is(err, ErrInvalidBundle) {
		t.Fatalf("duplicate buildinfo key error = %v", err)
	}
}
