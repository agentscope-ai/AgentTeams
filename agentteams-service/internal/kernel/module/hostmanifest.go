package module

// The host release pipeline converts a module's own v2 bundle manifest into
// the kernel loader's bundle manifest (55 §2, MFGraph M1.0a W1).
//
// A module ships manifest.json (id/version/protocol/.../sha256/signature) and
// is not coupled to the kernel loader; the kernel loader needs module +
// non-empty files[] and verifies bundle.sig (an ed25519 signature over the
// manifest bytes) before installing. This file implements that conversion:
//
//   - the module bundle is never modified in place: the source manifest.json,
//     BUILDINFO and the unpacked bytes stay byte-for-byte as shipped;
//   - files[] is generated from the unpacked files (including the source
//     manifest.json) and cross-checked against the release sha256sums.txt
//     and BUILDINFO;
//   - the result is written as a separate host-manifest.json plus bundle.sig
//     next to the unpacked bundle (both are excluded from files[]).

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Host artifact names. They are produced by the host pipeline from a module
// bundle and are never part of files[].
const (
	// HostManifestName is the kernel loader manifest generated from the
	// module's own manifest.json.
	HostManifestName = "host-manifest.json"
	// BundleSignatureName is the base64 ed25519 signature over the host
	// manifest bytes. Manager.Install reads it from the bundle directory.
	BundleSignatureName = "bundle.sig"
	// SourceManifestName is the module-owned v2 manifest inside the bundle.
	SourceManifestName = "manifest.json"
)

// SourceManifest is the module-owned v2 manifest the release pipeline reads.
// ID is the module's field name; host-shaped manifests that already use
// "module" are accepted too so the generator is reusable.
type SourceManifest struct {
	ID           string            `json:"id,omitempty"`
	Module       string            `json:"module,omitempty"`
	Version      string            `json:"version"`
	Protocol     int               `json:"protocol,omitempty"`
	Platforms    []string          `json:"platforms,omitempty"`
	Runtime      *ModuleRuntime    `json:"runtime,omitempty"`
	Requires     map[string]string `json:"requires,omitempty"`
	Migrations   *ModuleMigrations `json:"migrations,omitempty"`
	Health       *ModuleHealth     `json:"health,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	Routes       []string          `json:"routes,omitempty"`
	SHA256       string            `json:"sha256,omitempty"`
	Signature    string            `json:"signature,omitempty"`
}

// ModuleID is the module name declared by the source manifest (id first,
// then module for host-shaped input).
func (s *SourceManifest) ModuleID() string {
	if s == nil {
		return ""
	}
	if strings.TrimSpace(s.ID) != "" {
		return strings.TrimSpace(s.ID)
	}
	return strings.TrimSpace(s.Module)
}

// LoadSourceManifest reads and validates <bundleDir>/manifest.json without
// modifying it, returning the raw bytes for byte-preservation checks.
func LoadSourceManifest(bundleDir string) (*SourceManifest, []byte, error) {
	path := filepath.Join(bundleDir, SourceManifestName)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("module: read source manifest %s: %w", path, err)
	}
	var src SourceManifest
	if err := json.Unmarshal(raw, &src); err != nil {
		return nil, nil, fmt.Errorf("module: parse source manifest: %w", err)
	}
	if src.ModuleID() == "" {
		return nil, nil, fmt.Errorf("%w: source manifest id/module is required", ErrInvalidBundle)
	}
	if strings.TrimSpace(src.Version) == "" {
		return nil, nil, fmt.Errorf("%w: source manifest version is required", ErrInvalidBundle)
	}
	// Reuse the loader's v2 validation for the fields the host copies.
	probe := &BundleManifest{
		Protocol: src.Protocol, Platforms: src.Platforms, Runtime: src.Runtime,
		Requires: src.Requires, Migrations: src.Migrations, Health: src.Health,
		Capabilities: src.Capabilities, Routes: src.Routes,
	}
	if err := probe.ValidateV2(); err != nil {
		return nil, nil, err
	}
	return &src, raw, nil
}

// SHA256SumEntry is one line of a sha256sums.txt file.
type SHA256SumEntry struct {
	Hash string
	Name string
}

// ParseSHA256Sums parses GNU sha256sum output ("<64 hex>  <name>" or
// "<64 hex> *<name>"). Blank lines and "#" comments are ignored.
func ParseSHA256Sums(raw []byte) ([]SHA256SumEntry, error) {
	var out []SHA256SumEntry
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		// A checksum line is 64 hex chars, a two-char separator, then the name.
		if len(line) < 67 {
			return nil, fmt.Errorf("%w: sha256sums line %d is malformed", ErrInvalidBundle, i+1)
		}
		sum := strings.ToLower(line[:64])
		if _, err := hex.DecodeString(sum); err != nil {
			return nil, fmt.Errorf("%w: sha256sums line %d has a non-hex digest", ErrInvalidBundle, i+1)
		}
		sep := line[64:66]
		if sep != "  " && sep != " *" {
			return nil, fmt.Errorf("%w: sha256sums line %d has an unknown format", ErrInvalidBundle, i+1)
		}
		name := strings.TrimSpace(line[66:])
		if name == "" {
			return nil, fmt.Errorf("%w: sha256sums line %d has no file name", ErrInvalidBundle, i+1)
		}
		out = append(out, SHA256SumEntry{Hash: sum, Name: name})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: sha256sums file is empty", ErrInvalidBundle)
	}
	return out, nil
}

// BuildInfo is the parsed BUILDINFO text (key=value lines).
type BuildInfo struct {
	Module      string
	Version     string
	Commit      string
	GoVersion   string
	SourceEpoch string
	Values      map[string]string
}

// ParseBuildInfo parses the bundle's BUILDINFO (key=value per line).
func ParseBuildInfo(raw []byte) (*BuildInfo, error) {
	bi := &BuildInfo{Values: map[string]string{}}
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		idx := strings.IndexByte(trimmed, '=')
		if idx <= 0 {
			return nil, fmt.Errorf("%w: BUILDINFO line %d is not key=value", ErrInvalidBundle, i+1)
		}
		key := strings.TrimSpace(trimmed[:idx])
		value := strings.TrimSpace(trimmed[idx+1:])
		if _, dup := bi.Values[key]; dup {
			return nil, fmt.Errorf("%w: BUILDINFO key %q appears twice", ErrInvalidBundle, key)
		}
		bi.Values[key] = value
	}
	bi.Module = bi.Values["module"]
	bi.Version = bi.Values["version"]
	bi.Commit = bi.Values["commit"]
	bi.GoVersion = bi.Values["go"]
	bi.SourceEpoch = bi.Values["source_date_epoch"]
	if bi.Module == "" || bi.Version == "" {
		return nil, fmt.Errorf("%w: BUILDINFO must declare module and version", ErrInvalidBundle)
	}
	return bi, nil
}

// HostManifestOptions is the pipeline input for one conversion.
type HostManifestOptions struct {
	// BundleDir is the unpacked bundle root (contains manifest.json).
	BundleDir string
	// SHA256SumsPath is the release sha256sums.txt; optional but a release
	// hard gate: every entry that can be resolved next to the bundle or in
	// BundleDir is verified, and at least one entry must resolve.
	SHA256SumsPath string
	// BuildInfoPath is the release BUILDINFO(.txt); when set, module/version
	// must match the source manifest and commit becomes git_commit.
	BuildInfoPath string
	// ArchivePath is the release tarball (e.g. ...tar.zst) to verify against
	// sha256sums.txt. Optional: when empty, sums entries are resolved next to
	// BundleDir and inside it.
	ArchivePath string
	// Channel is the host channel (alpha/beta/stable); required.
	Channel string
	// PrivateKey signs the host manifest; nil = unsigned bundle (the
	// installer accepts it only when no trusted key is configured).
	PrivateKey ed25519.PrivateKey
	// OutputDir is where host-manifest.json is written; empty = BundleDir.
	// bundle.sig always goes into BundleDir (where Manager.Install reads it).
	OutputDir string
}

// HostManifestResult is one completed conversion.
type HostManifestResult struct {
	Manifest       *BundleManifest
	Raw            []byte
	ManifestPath   string
	SignaturePath  string
	ArchiveSHA256  string
	VerifiedSums   []string
	UnverifiedSums []string
}

// BuildHostManifest parses the unpacked bundle and produces the host
// manifest bytes (signed when a key is supplied). It only reads BundleDir.
func BuildHostManifest(opts HostManifestOptions) (*HostManifestResult, error) {
	bundleDir := strings.TrimSpace(opts.BundleDir)
	if bundleDir == "" {
		return nil, fmt.Errorf("%w: bundle dir is required", ErrInvalidBundle)
	}
	channel := strings.TrimSpace(opts.Channel)
	if channel == "" {
		return nil, fmt.Errorf("%w: channel is required", ErrInvalidBundle)
	}
	if !validBundleToken(channel) {
		return nil, fmt.Errorf("%w: channel %q is not a safe token", ErrInvalidBundle, channel)
	}
	src, _, err := LoadSourceManifest(bundleDir)
	if err != nil {
		return nil, err
	}
	moduleID := src.ModuleID()
	if !validBundleToken(moduleID) || !validBundleToken(src.Version) {
		return nil, fmt.Errorf("%w: module %q or version %q is not a safe token", ErrInvalidBundle, moduleID, src.Version)
	}

	files, err := hostManifestFiles(bundleDir)
	if err != nil {
		return nil, err
	}
	if !containsBundleFile(files, SourceManifestName) {
		return nil, fmt.Errorf("%w: bundle does not contain %s", ErrInvalidBundle, SourceManifestName)
	}

	res := &HostManifestResult{VerifiedSums: nil, UnverifiedSums: nil}
	if opts.SHA256SumsPath != "" {
		archiveSHA, verified, unverified, err := verifySHA256Sums(opts.SHA256SumsPath, bundleDir, opts.ArchivePath)
		if err != nil {
			return nil, err
		}
		res.ArchiveSHA256, res.VerifiedSums, res.UnverifiedSums = archiveSHA, verified, unverified
	}

	gitCommit := ""
	builtAt := ""
	if opts.BuildInfoPath != "" {
		raw, err := os.ReadFile(opts.BuildInfoPath)
		if err != nil {
			return nil, fmt.Errorf("module: read BUILDINFO %s: %w", opts.BuildInfoPath, err)
		}
		bi, err := ParseBuildInfo(raw)
		if err != nil {
			return nil, err
		}
		if bi.Module != moduleID {
			return nil, fmt.Errorf("%w: BUILDINFO module %q does not match source manifest module %q", ErrInvalidBundle, bi.Module, moduleID)
		}
		if bi.Version != src.Version {
			return nil, fmt.Errorf("%w: BUILDINFO version %q does not match source manifest version %q", ErrInvalidBundle, bi.Version, src.Version)
		}
		gitCommit = bi.Commit
		if bi.SourceEpoch != "" {
			if epoch, err := strconv.ParseInt(bi.SourceEpoch, 10, 64); err == nil {
				builtAt = time.Unix(epoch, 0).UTC().Format(time.RFC3339)
			}
		}
	}

	sha256Info := src.SHA256
	if res.ArchiveSHA256 != "" {
		sha256Info = res.ArchiveSHA256
	}
	man := &BundleManifest{
		Module: moduleID, Version: src.Version, Channel: channel,
		GitCommit: gitCommit, BuiltAt: builtAt, Files: files,
		Protocol: src.Protocol, Platforms: src.Platforms, Runtime: src.Runtime,
		Requires: src.Requires, Migrations: src.Migrations, Health: src.Health,
		Capabilities: src.Capabilities, Routes: src.Routes,
		SHA256: sha256Info, Signature: src.Signature,
	}
	if err := man.ValidateV2(); err != nil {
		return nil, err
	}
	if err := man.CheckPlatform(runtime.GOOS, runtime.GOARCH); err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("module: encode host manifest: %w", err)
	}
	raw = append(raw, '\n')
	res.Manifest, res.Raw = man, raw
	if opts.PrivateKey != nil {
		res.SignaturePath = filepath.Join(bundleDir, BundleSignatureName)
	}
	return res, nil
}

// WriteHostManifest builds the host manifest and writes host-manifest.json
// (into opts.OutputDir, default BundleDir) and, when signing, bundle.sig into
// BundleDir. It never rewrites a source bundle file.
func WriteHostManifest(opts HostManifestOptions) (*HostManifestResult, error) {
	res, err := BuildHostManifest(opts)
	if err != nil {
		return nil, err
	}
	outDir := strings.TrimSpace(opts.OutputDir)
	if outDir == "" {
		outDir = opts.BundleDir
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("module: create host manifest dir: %w", err)
	}
	res.ManifestPath = filepath.Join(outDir, HostManifestName)
	if err := os.WriteFile(res.ManifestPath, res.Raw, 0o644); err != nil {
		return nil, fmt.Errorf("module: write %s: %w", HostManifestName, err)
	}
	if opts.PrivateKey != nil {
		sig := SignManifest(opts.PrivateKey, res.Raw)
		res.SignaturePath = filepath.Join(opts.BundleDir, BundleSignatureName)
		if err := os.WriteFile(res.SignaturePath, []byte(sig+"\n"), 0o644); err != nil {
			return nil, fmt.Errorf("module: write %s: %w", BundleSignatureName, err)
		}
	}
	return res, nil
}

// hostManifestFiles hashes every regular file in the unpacked bundle, sorted
// by name. Host artifacts from an earlier conversion are excluded; the source
// files themselves are only read.
func hostManifestFiles(bundleDir string) ([]BundleFile, error) {
	var files []BundleFile
	err := filepath.WalkDir(bundleDir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(bundleDir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == HostManifestName || rel == BundleSignatureName {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: bundle contains a symlink %q", ErrInvalidBundle, rel)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%w: bundle contains a non-regular file %q", ErrInvalidBundle, rel)
		}
		sum, size, err := hashFileBytes(path)
		if err != nil {
			return fmt.Errorf("module: hash %q: %w", rel, err)
		}
		files = append(files, BundleFile{Name: rel, SHA256: sum, Size: size})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("module: scan bundle: %w", err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%w: bundle contains no files", ErrInvalidBundle)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return files, nil
}

func containsBundleFile(files []BundleFile, name string) bool {
	for _, f := range files {
		if f.Name == name {
			return true
		}
	}
	return false
}

func hashFileBytes(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// verifySHA256Sums checks the release checksums. Entries naming a file inside
// the bundle or next to it are verified; an archive whose basename appears in
// the sums is verified too. Entries for other architectures cannot be
// resolved in a single-architecture workspace and are reported as unverified,
// but at least one entry (and the archive, when given) must verify.
func verifySHA256Sums(sumsPath, bundleDir, archivePath string) (archiveSHA string, verified, unverified []string, err error) {
	raw, err := os.ReadFile(sumsPath)
	if err != nil {
		return "", nil, nil, fmt.Errorf("module: read sha256sums %s: %w", sumsPath, err)
	}
	entries, err := ParseSHA256Sums(raw)
	if err != nil {
		return "", nil, nil, err
	}
	releaseDir := filepath.Dir(strings.TrimRight(bundleDir, string(filepath.Separator)))
	archiveBase := ""
	if archivePath != "" {
		archiveBase = filepath.Base(archivePath)
	}
	archiveMatched := archiveBase == ""
	for _, e := range entries {
		name := filepath.Clean(e.Name)
		candidates := []string{filepath.Join(bundleDir, name), filepath.Join(releaseDir, name)}
		if archiveBase != "" && filepath.Base(name) == archiveBase {
			candidates = append([]string{archivePath}, candidates...)
			archiveMatched = true
		}
		got, resolved := "", ""
		for _, cand := range candidates {
			info, statErr := os.Stat(cand)
			if statErr != nil || !info.Mode().IsRegular() {
				continue
			}
			sum, _, hashErr := hashFileBytes(cand)
			if hashErr != nil {
				return "", nil, nil, fmt.Errorf("module: hash sha256sums entry %q: %w", e.Name, hashErr)
			}
			got, resolved = sum, cand
			break
		}
		if resolved == "" {
			unverified = append(unverified, e.Name)
			continue
		}
		if !strings.EqualFold(got, e.Hash) {
			return "", nil, nil, fmt.Errorf("%w: sha256sums entry %q: got %s, want %s", ErrInvalidBundle, e.Name, got, e.Hash)
		}
		verified = append(verified, e.Name)
		if archiveBase != "" && filepath.Base(name) == archiveBase {
			archiveSHA = got
		}
	}
	if len(verified) == 0 {
		return "", nil, nil, fmt.Errorf("%w: sha256sums.txt does not cover %s or its archive", ErrInvalidBundle, bundleDir)
	}
	if !archiveMatched {
		return "", nil, nil, fmt.Errorf("%w: archive %q does not appear in sha256sums.txt", ErrInvalidBundle, archiveBase)
	}
	return archiveSHA, verified, unverified, nil
}

// validBundleToken rejects names that are unsafe as a single path component
// or a JSON identity token.
func validBundleToken(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 128 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}
