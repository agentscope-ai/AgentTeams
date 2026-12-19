package operations

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

//go:embed task-operations.json
var taskManifest []byte

//go:embed resources-operations.json
var resourcesManifest []byte

//go:embed config-operations.json
var configManifest []byte

// manifests is the single source set for the generated CLI/Skill/catalog.
// Adding a module means adding its manifest here; the drift test enforces that
// every module's generated Skill is up to date.
var manifests = map[string][]byte{
	"task":      taskManifest,
	"resources": resourcesManifest,
	"config":    configManifest,
}

// Modules returns the embedded module catalogs, sorted.
func Modules() []string {
	out := make([]string, 0, len(manifests))
	for name := range manifests {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Operation is one entry of the single-source operation catalog. The same
// manifest feeds the HTTP catalog, the CLI listing and the generated Skill.
type Operation struct {
	Name        string  `json:"name"`
	Group       string  `json:"group"`
	Method      string  `json:"method"`
	Path        string  `json:"path"`
	Action      string  `json:"action"`
	Kind        string  `json:"kind"`
	Audit       bool    `json:"audit"`
	Description string  `json:"description"`
	Params      []Param `json:"params,omitempty"`
}

// Param is one request parameter.
type Param struct {
	Name        string `json:"name"`
	In          string `json:"in"`
	Required    bool   `json:"required"`
	Description string `json:"description,omitempty"`
}

// Catalog is the parsed operation manifest.
type Catalog struct {
	Version    string      `json:"version"`
	Module     string      `json:"module"`
	Operations []Operation `json:"operations"`
}

// Load parses the task module manifest (backward-compatible default).
func Load() (*Catalog, error) { return LoadModule("task") }

// LoadModule parses one module's embedded manifest.
func LoadModule(module string) (*Catalog, error) {
	raw, ok := manifests[module]
	if !ok {
		return nil, fmt.Errorf("operations: unknown module %q", module)
	}
	var c Catalog
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("operations: parse manifest %s: %w", module, err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if c.Module != module {
		return nil, fmt.Errorf("operations: manifest %s declares module %q", module, c.Module)
	}
	return &c, nil
}

// LoadAll parses every embedded module catalog (sorted by module).
func LoadAll() ([]*Catalog, error) {
	out := make([]*Catalog, 0, len(manifests))
	for _, name := range Modules() {
		c, err := LoadModule(name)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// Validate checks the catalog invariants.
func (c *Catalog) Validate() error {
	if c.Version == "" || c.Module == "" {
		return fmt.Errorf("operations: version and module are required")
	}
	seen := map[string]bool{}
	for i := range c.Operations {
		op := &c.Operations[i]
		if op.Name == "" || op.Path == "" || op.Action == "" || op.Kind == "" {
			return fmt.Errorf("operations: operation %d needs name/path/action/kind", i)
		}
		if seen[op.Name] {
			return fmt.Errorf("operations: duplicate operation %q", op.Name)
		}
		seen[op.Name] = true
		switch op.Method {
		case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		default:
			return fmt.Errorf("operations: %s has invalid method %q", op.Name, op.Method)
		}
		if !strings.HasPrefix(op.Path, "/") {
			return fmt.Errorf("operations: %s path must be absolute", op.Name)
		}
	}
	return nil
}

// Sorted returns operations sorted by name.
func (c *Catalog) Sorted() []Operation {
	out := append([]Operation(nil), c.Operations...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// SkillMarkdown renders the generated Skill document.
func (c *Catalog) SkillMarkdown() []byte {
	var b strings.Builder
	b.WriteString("# " + strings.Title(c.Module) + " module operations\n\n")
	b.WriteString("Generated from agentteams-service/internal/kernel/operations/" + c.Module + "-operations.json — do not edit.\n\n")
	b.WriteString("Regenerate with: go run ./cmd/gen-operations -module " + c.Module + "\n\n")
	b.WriteString("| Operation | Method | Path | Authz | Audit | Description |\n")
	b.WriteString("|---|---|---|---|---|---|\n")
	for _, op := range c.Sorted() {
		audit := "no"
		if op.Audit {
			audit = "yes"
		}
		b.WriteString(fmt.Sprintf("| `%s` | %s | `%s` | %s/%s | %s | %s |\n", op.Name, op.Method, op.Path, op.Action, op.Kind, audit, op.Description))
	}
	b.WriteString("\n## Parameters\n\n")
	for _, op := range c.Sorted() {
		if len(op.Params) == 0 {
			continue
		}
		b.WriteString(fmt.Sprintf("### %s\n\n", op.Name))
		for _, p := range op.Params {
			req := ""
			if p.Required {
				req = " (required)"
			}
			b.WriteString(fmt.Sprintf("- `%s` (%s)%s — %s\n", p.Name, p.In, req, p.Description))
		}
		b.WriteString("\n")
	}
	return []byte(b.String())
}

// ServeHTTP serves GET /internal/v1/operations.
func ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c, err := Load()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(c)
}
