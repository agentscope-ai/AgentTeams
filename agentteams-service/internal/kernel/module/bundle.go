package module

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// BundleManifest describes one installable module bundle (wheel, binary or
// directory tree). The verifier checks every listed file before the kernel
// installs or updates a module.
type BundleManifest struct {
	Module         string       `json:"module"`
	Version        string       `json:"version"`
	Channel        string       `json:"channel"`
	GitCommit      string       `json:"git_commit,omitempty"`
	PythonRequires string       `json:"python_requires,omitempty"`
	BuiltAt        string       `json:"built_at,omitempty"`
	Files          []BundleFile `json:"files"`

	// v2 fields (55 §2). All optional so v1 bundles keep validating.
	Protocol     int               `json:"protocol,omitempty"`
	Platforms    []string          `json:"platforms,omitempty"`
	Runtime      *ModuleRuntime    `json:"runtime,omitempty"`
	Requires     map[string]string `json:"requires,omitempty"`
	Migrations   *ModuleMigrations `json:"migrations,omitempty"`
	Health       *ModuleHealth     `json:"health,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	Routes       []string          `json:"routes,omitempty"`

	// Informational fields carried over from the module's own manifest by the
	// host release pipeline (see hostmanifest.go). The kernel authenticates
	// bundles with bundle.sig over the whole manifest; these two are recorded
	// only so the installed manifest keeps the source's provenance values.
	SHA256    string `json:"sha256,omitempty"`
	Signature string `json:"signature,omitempty"`
}

// ModuleRuntime is the v2 runtime declaration.
type ModuleRuntime struct {
	Type       string   `json:"type"`
	Entrypoint []string `json:"entrypoint,omitempty"`
	Args       []string `json:"args,omitempty"`
}

// ModuleMigrations is the v2 migration command declaration.
type ModuleMigrations struct {
	Command []string `json:"command,omitempty"`
	Dir     string   `json:"dir,omitempty"`
}

// ModuleHealth is the v2 health/readiness declaration.
type ModuleHealth struct {
	Path           string `json:"path,omitempty"`
	Ready          string `json:"ready,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

// BundleFile is one file covered by the manifest.
type BundleFile struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// ErrInvalidBundle marks a malformed manifest or a hash mismatch.
var ErrInvalidBundle = errors.New("module: invalid bundle")

// LoadManifest reads and validates a bundle manifest.
func LoadManifest(path string) (*BundleManifest, error) {
	m, _, err := LoadManifestBytes(path)
	return m, err
}

// LoadManifestBytes reads and validates a manifest, returning the raw bytes
// for signature verification.
func LoadManifestBytes(path string) (*BundleManifest, []byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("module: read manifest: %w", err)
	}
	var m BundleManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, nil, fmt.Errorf("module: parse manifest: %w", err)
	}
	if strings.TrimSpace(m.Module) == "" || strings.TrimSpace(m.Version) == "" {
		return nil, nil, fmt.Errorf("%w: module and version are required", ErrInvalidBundle)
	}
	if len(m.Files) == 0 {
		return nil, nil, fmt.Errorf("%w: no files listed", ErrInvalidBundle)
	}
	if err := m.ValidateV2(); err != nil {
		return nil, nil, err
	}
	return &m, raw, nil
}

// IsV2 reports whether any v2 manifest field is present.
func (m *BundleManifest) IsV2() bool {
	return m.Protocol > 0 || len(m.Platforms) > 0 || m.Runtime != nil || len(m.Requires) > 0 || m.Migrations != nil || m.Health != nil || len(m.Capabilities) > 0 || len(m.Routes) > 0
}

// ValidateV2 checks the optional v2 manifest fields when present.
func (m *BundleManifest) ValidateV2() error {
	if m.Protocol < 0 {
		return fmt.Errorf("%w: protocol must be >= 0", ErrInvalidBundle)
	}
	if m.Runtime != nil {
		switch m.Runtime.Type {
		case "binary", "python-venv", "node", "python":
		default:
			return fmt.Errorf("%w: runtime type %q is not supported", ErrInvalidBundle, m.Runtime.Type)
		}
		if len(m.Runtime.Entrypoint) == 0 {
			return fmt.Errorf("%w: runtime.entrypoint is required", ErrInvalidBundle)
		}
	}
	if m.Health != nil {
		if m.Health.TimeoutSeconds < 0 {
			return fmt.Errorf("%w: health.timeout_seconds must be >= 0", ErrInvalidBundle)
		}
	}
	for _, r := range m.Routes {
		if !strings.HasPrefix(r, "/") {
			return fmt.Errorf("%w: routes must be absolute: %q", ErrInvalidBundle, r)
		}
	}
	for _, p := range m.Platforms {
		if !strings.Contains(p, "/") {
			return fmt.Errorf("%w: platforms entries must be os/arch: %q", ErrInvalidBundle, p)
		}
	}
	return nil
}

// Digest returns the stable sha256 of the module identity + file set, used
// by modules.lock. Two bundles with the same module/version/content hash to
// the same digest.
func (m *BundleManifest) Digest() string {
	type fileDigest struct {
		Name   string `json:"name"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	}
	files := make([]fileDigest, 0, len(m.Files))
	for _, f := range m.Files {
		files = append(files, fileDigest{Name: f.Name, SHA256: strings.ToLower(f.SHA256), Size: f.Size})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	raw, _ := json.Marshal(map[string]any{"module": m.Module, "version": m.Version, "files": files})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Verify checks every listed file: the name must stay inside dir, the size
// must match, and the SHA-256 must match.
func (m *BundleManifest) Verify(dir string) error {
	for _, f := range m.Files {
		name := filepath.Clean(f.Name)
		if name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) || filepath.IsAbs(name) {
			return fmt.Errorf("%w: unsafe file name %q", ErrInvalidBundle, f.Name)
		}
		full := filepath.Join(dir, name)
		info, err := os.Stat(full)
		if err != nil {
			return fmt.Errorf("module: bundle file %q: %w", f.Name, err)
		}
		if f.Size != 0 && info.Size() != f.Size {
			return fmt.Errorf("%w: %q size %d, want %d", ErrInvalidBundle, f.Name, info.Size(), f.Size)
		}
		got, err := FileSHA256(full)
		if err != nil {
			return fmt.Errorf("module: hash %q: %w", f.Name, err)
		}
		if !strings.EqualFold(got, f.SHA256) {
			return fmt.Errorf("%w: %q sha256 %s, want %s", ErrInvalidBundle, f.Name, got, f.SHA256)
		}
	}
	return nil
}

// DeclaredExecutables returns the bundle files that must be executable after
// installation: runtime.entrypoint[0] and migrations.command[0]. The bundle
// format carries no per-file mode bit, so a module declares its executables
// through the runtime/migrations commands; other files stay 0644.
func (m *BundleManifest) DeclaredExecutables() []string {
	var out []string
	if m.Runtime != nil && len(m.Runtime.Entrypoint) > 0 {
		out = append(out, m.Runtime.Entrypoint[0])
	}
	if m.Migrations != nil && len(m.Migrations.Command) > 0 {
		out = append(out, m.Migrations.Command[0])
	}
	return out
}

// ApplyExecutableModes chmods the manifest-declared executables inside the
// installed version directory. Names that resolve outside dir or that do not
// exist on disk (a PATH-resolved command) are ignored; a chmod failure on an
// existing declared file is an error.
func (m *BundleManifest) ApplyExecutableModes(dir string) error {
	seen := map[string]bool{}
	for _, name := range m.DeclaredExecutables() {
		clean := filepath.Clean(strings.TrimSpace(name))
		if clean == "." || clean == ".." || filepath.IsAbs(clean) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			continue
		}
		if seen[clean] {
			continue
		}
		seen[clean] = true
		full := filepath.Join(dir, clean)
		info, err := os.Stat(full)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := os.Chmod(full, 0o755); err != nil {
			return fmt.Errorf("module: make %q executable: %w", clean, err)
		}
	}
	return nil
}

// FileSHA256 returns the lowercase hex SHA-256 of a file.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
