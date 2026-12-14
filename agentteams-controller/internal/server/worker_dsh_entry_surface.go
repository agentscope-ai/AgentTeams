package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

// DSH dynamic entry-config surface (the P0-4 "plugin-is-everything" slice).
//
// The DSH headless profile composes its configuration from loader entries
// (live dump: dsh --profile headless --dump-config-schema -> 111 entries, 77
// with a schema). This surface exposes every schemaful, non-protected entry
// (credential and infrastructure entries stay protected) as a per-worker,
// schema-backed config surface; installing or removing a plugin changes the
// writable set with the inventory (plugin-is-everything):
//
//   - GET  /api/v1/workers/{name}/dsh-config-surface returns the inventory
//     (id/name/status), the schemaful writable entries with their schema field
//     names and defaults, and the inventory hash the surface identity carries.
//   - PUT  /api/v1/workers/{name}/dsh-config-surface {id, config} validates
//     the entry is schemaful and not protected, the config keys are declared
//     fields of the entry schema (credential fields excluded), and writes the loader patch
//     entry {id, config} into the profile cordis.patch.yml plus its OSS copy
//     (agents/<worker>/runtime/dsh/profile-patch.yml). The worker restart (or
//     the next container start) applies the profile.
//
// Credentials are never exposed or writable; account/credential/gateway and
// loader-infrastructure entries stay protected. The read-only raw schema
// channel remains GET /api/v1/workers/{name}/dsh-schema.

// dshEntryProtectedIDs / dshEntryProtectedNameParts keep infrastructure and
// credential-bearing entries out of the dynamic surface. Everything else
// follows the worker's own dump schema: a schemaful entry with at least one
// plain-typed, non-credential field is writable, so installing or removing a
// plugin changes the writable set with the inventory (plugin-is-everything).
var dshEntryProtectedIDs = map[string]bool{
	"plugin-manager": true, "hmr": true, "typert-loader": true, "typert-gateway": true,
}

var dshEntryProtectedNameParts = []string{
	"account", "credential", "gateway", "plugin-manager", "hmr", "loader",
}

func dshEntryProtected(id, name string) bool {
	if dshEntryProtectedIDs[id] {
		return true
	}
	lower := strings.ToLower(name)
	for _, part := range dshEntryProtectedNameParts {
		if strings.Contains(lower, part) {
			return true
		}
	}
	return false
}

// dshEntryCredentialFields never appear on the dynamic surface and are
// rejected on write (credential handling belongs to the Worker auth surface).
var dshEntryCredentialFields = map[string]bool{
	"apiKey": true, "apiKeyEnv": true, "password": true, "secret": true,
	"token": true, "accessToken": true, "credentials": true,
}

// dshEntryFieldTypes maps an entry's schema field name to its JSON type
// ("integer", "number", "string", "boolean", "array", "object", or "" when
// the schema carries no plain type for the field).
type dshEntryFieldTypes map[string]string

// dshEntrySchemaFields reads the field names (and plain JSON types) from a
// configN definition. The DSH dump wraps the object branch in anyOf (the
// other branch is the loader expression escape); a field may itself be anyOf
// with a nullable type. A field with no plain type (including a nullable-only
// or deprecated anyOf slot) is skipped entirely: it cannot be rendered or
// validated.
func dshEntrySchemaFields(def map[string]any) ([]string, dshEntryFieldTypes) {
	props := dshEntrySchemaProperties(def)
	fields := make([]string, 0, len(props))
	types := dshEntryFieldTypes{}
	for name, raw := range props {
		if name == "" || dshEntryCredentialFields[name] {
			continue
		}
		t := ""
		if prop, ok := raw.(map[string]any); ok {
			t = dshSchemaPlainType(prop)
		}
		// A field with no plain type (e.g. rc.2 agent-loop.agents: anyOf
		// [{}, {$ref expression}], deprecated/ignored) or only null is a
		// dead slot: never offer it as writable.
		if t == "" || t == "null" {
			continue
		}
		fields = append(fields, name)
		if t != "" {
			types[name] = t
		}
	}
	sort.Strings(fields)
	return fields, types
}

func dshEntrySchemaProperties(def map[string]any) map[string]any {
	if def == nil {
		return nil
	}
	if branches, ok := def["anyOf"].([]any); ok {
		for _, raw := range branches {
			if branch, ok := raw.(map[string]any); ok {
				if props, ok := branch["properties"].(map[string]any); ok && len(props) > 0 {
					return props
				}
			}
		}
	}
	if props, ok := def["properties"].(map[string]any); ok && len(props) > 0 {
		return props
	}
	return nil
}

func dshSchemaPlainType(node map[string]any) string {
	if t, ok := node["type"].(string); ok && t != "" {
		return t
	}
	if list, ok := node["type"].([]any); ok {
		for _, item := range list {
			if s, ok := item.(string); ok && s != "" && s != "null" {
				return s
			}
		}
	}
	if branches, ok := node["anyOf"].([]any); ok {
		for _, raw := range branches {
			branch, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if _, isRef := branch["$ref"]; isRef {
				continue
			}
			if t := dshSchemaPlainType(branch); t != "" {
				return t
			}
		}
	}
	if props, ok := node["properties"].(map[string]any); ok && len(props) > 0 {
		return "object"
	}
	return ""
}

func dshSchemaFieldDefault(node map[string]any) (any, bool) {
	if v, ok := node["default"]; ok {
		return v, true
	}
	return nil, false
}

// dshEntryInventory is the parsed dump: entries plus the schema definitions.
type dshEntryInventory struct {
	Entries []dshEntryRecord
	Defs    map[string]any
	Hash    string
	Schema  string
}

type dshEntryRecord struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	ConfigRef string `json:"configRef,omitempty"`
}

// dshReadEntryInventory runs the same read-only schema dump as the dsh-schema
// endpoint and folds the entries into the inventory identity. The hash is the
// surface identity: installing or removing a plugin changes the entries list
// and therefore the hash.
func dshReadEntryInventory(ctx context.Context, eb dshPluginExecer, name string) (*dshEntryInventory, error) {
	home := "/root/agentteams-fs/agents/" + name + "/.dsh"
	cmd := []string{"sh", "-c", "DSH_HOME=" + home + " dsh --profile headless --dump-config-schema | head -c 4000000"}
	out, stderr, exit, err := eb.Exec(ctx, name, cmd, dshPluginsExecTimeout)
	if err != nil || exit != 0 {
		return nil, fmt.Errorf("dsh schema dump failed: %s", strings.TrimSpace(stderr))
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		return nil, fmt.Errorf("dsh schema dump is not valid JSON")
	}
	xc, _ := doc["x-cordis"].(map[string]any)
	rawEntries, _ := xc["entries"].([]any)
	records := make([]dshEntryRecord, 0, len(rawEntries))
	for _, raw := range rawEntries {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		rec := dshEntryRecord{}
		rec.ID, _ = entry["id"].(string)
		rec.Name, _ = entry["name"].(string)
		rec.Status, _ = entry["status"].(string)
		rec.ConfigRef, _ = entry["configRef"].(string)
		if rec.ID == "" {
			continue
		}
		records = append(records, rec)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].ID < records[j].ID })
	canonical, _ := json.Marshal(records)
	sum := sha256.Sum256(canonical)
	defs, _ := doc["$defs"].(map[string]any)
	return &dshEntryInventory{
		Entries: records,
		Defs:    defs,
		Hash:    hex.EncodeToString(sum[:]),
		Schema:  out,
	}, nil
}

func (inv *dshEntryInventory) defFor(configRef string) map[string]any {
	if inv == nil || inv.Defs == nil {
		return nil
	}
	ref := strings.TrimPrefix(configRef, "#/$defs/")
	if ref == configRef || ref == "" {
		return nil
	}
	def, _ := inv.Defs[ref].(map[string]any)
	return def
}

type dshEntrySurfaceEntry struct {
	ID        string             `json:"id"`
	Name      string             `json:"name"`
	Status    string             `json:"status"`
	ConfigRef string             `json:"config_ref,omitempty"`
	Writable  bool               `json:"writable"`
	Fields    []string           `json:"fields,omitempty"`
	Defaults  map[string]any     `json:"defaults,omitempty"`
	Types     dshEntryFieldTypes `json:"types,omitempty"`
}

// EntrySurface serves GET /api/v1/workers/{name}/dsh-config-surface.
func (h *dshPluginHandler) EntrySurface(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	eb, _, ok := h.dshPluginScope(w, r, name)
	if !ok {
		return
	}
	inv, err := dshReadEntryInventory(r.Context(), eb, name)
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, err.Error())
		return
	}
	schemaful := 0
	out := make([]dshEntrySurfaceEntry, 0, len(inv.Entries))
	writableIDs := []string{}
	for _, rec := range inv.Entries {
		if rec.Status == "schema" {
			schemaful++
		}
		row := dshEntrySurfaceEntry{
			ID: rec.ID, Name: rec.Name, Status: rec.Status, ConfigRef: rec.ConfigRef,
		}
		if rec.Status == "schema" && !dshEntryProtected(rec.ID, rec.Name) {
			if props := dshEntrySchemaProperties(inv.defFor(rec.ConfigRef)); props != nil {
				fields, types := dshEntrySchemaFields(inv.defFor(rec.ConfigRef))
				if len(fields) > 0 {
					row.Writable = true
					row.Fields = fields
					if len(types) > 0 {
						row.Types = types
					}
					defaults := map[string]any{}
					for _, field := range fields {
						if node, ok := props[field].(map[string]any); ok {
							if def, ok := dshSchemaFieldDefault(node); ok {
								defaults[field] = def
							}
						}
					}
					if len(defaults) > 0 {
						row.Defaults = defaults
					}
					writableIDs = append(writableIDs, rec.ID)
				}
			}
		}
		out = append(out, row)
	}
	sort.Strings(writableIDs)
	sum := sha256.Sum256([]byte(inv.Schema))
	writeDshPluginsJSON(w, http.StatusOK, map[string]any{
		"worker":          name,
		"source":          "dsh --profile headless --dump-config-schema",
		"inventory_hash":  inv.Hash,
		"schema_sha256":   hex.EncodeToString(sum[:]),
		"entry_count":     len(inv.Entries),
		"schemaful_count": schemaful,
		"allowlist":       writableIDs,
		"entries":         out,
	})
}

// PutEntryConfig serves PUT /api/v1/workers/{name}/dsh-config-surface.
// Body: {"id": "<entry id>", "config": {...}}. The entry must be schemaful
// and not a protected entry; every config key must be a declared,
// non-credential field of that entry's own schema; the value type must match
// a plain JSON type declared for the field. The config replaces the entry's
// patch-layer config (merge is not supported: DSH's loader patch replaces the
// whole entry config).
func (h *dshPluginHandler) PutEntryConfig(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	eb, _, ok := h.dshPluginScope(w, r, name)
	if !ok {
		return
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil && caller.Role == authpkg.RoleTeamLeader {
		httputil.WriteError(w, http.StatusForbidden, "team leaders have read-only access to DSH plugin management")
		return
	}
	body, ok := readDshPluginsBody(w, r)
	if !ok {
		return
	}
	var req struct {
		ID     string         `json:"id"`
		Config map[string]any `json:"config"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.ID == "" || req.Config == nil {
		httputil.WriteError(w, http.StatusBadRequest, "id and a JSON object config are required")
		return
	}
	if !dshPluginNamePattern.MatchString(req.ID) {
		httputil.WriteError(w, http.StatusBadRequest, "invalid entry id")
		return
	}
	inv, err := dshReadEntryInventory(r.Context(), eb, name)
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, err.Error())
		return
	}
	var rec *dshEntryRecord
	for i := range inv.Entries {
		if inv.Entries[i].ID == req.ID {
			rec = &inv.Entries[i]
			break
		}
	}
	if rec == nil || rec.Status != "schema" {
		httputil.WriteError(w, http.StatusUnprocessableEntity, "entry has no config schema on this worker")
		return
	}
	if dshEntryProtected(rec.ID, rec.Name) {
		httputil.WriteError(w, http.StatusUnprocessableEntity, "entry is protected on the dynamic config surface")
		return
	}
	fields, types := dshEntrySchemaFields(inv.defFor(rec.ConfigRef))
	allowed := map[string]bool{}
	for _, field := range fields {
		allowed[field] = true
	}
	for key, value := range req.Config {
		if dshEntryCredentialFields[key] {
			httputil.WriteError(w, http.StatusUnprocessableEntity, "credential field is not writable through this surface: "+key)
			return
		}
		if !allowed[key] {
			httputil.WriteError(w, http.StatusUnprocessableEntity, "unknown field for entry "+req.ID+": "+key)
			return
		}
		if want := types[key]; want != "" && !dshValueMatchesType(value, want) {
			httputil.WriteError(w, http.StatusUnprocessableEntity, "field "+key+" expects "+want)
			return
		}
	}
	if err := h.writeDshPatchEntry(r.Context(), eb, name, req.ID, req.Config); err != nil {
		httputil.WriteError(w, http.StatusBadGateway, err.Error())
		return
	}
	if h.audit != nil {
		h.auditDshPluginsWrite(r.Context(), name, "entry_config", req.ID, authpkg.CallerFromContext(r.Context()))
	}
	writeDshPluginsJSON(w, http.StatusOK, map[string]any{
		"ok": true, "entry": req.ID, "restartRequired": true,
	})
}

func dshValueMatchesType(value any, want string) bool {
	switch want {
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "integer":
		f, ok := value.(float64)
		return ok && f == float64(int64(f))
	case "number":
		_, ok := value.(float64)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	default:
		return true
	}
}

// writeDshPatchEntry writes {id, config} into the profile patch layer in the
// container and persists the same document to OSS (the copy the entrypoint
// restores at worker start). It mirrors PutPluginConfig's storage contract.
func (h *dshPluginHandler) writeDshPatchEntry(ctx context.Context, eb dshPluginExecer, name, entryID string, cfg map[string]any) error {
	read := []string{"sh", "-c", dshProfileDirShell + `; cat "$D/cordis.patch.yml" 2>/dev/null; exit 0`}
	out, _, _, err := eb.Exec(ctx, name, read, dshPluginsExecTimeout)
	if err != nil {
		return fmt.Errorf("worker exec failed: %w", err)
	}
	entries := []map[string]any{}
	if strings.TrimSpace(out) != "" {
		if err := yaml.Unmarshal([]byte(out), &entries); err != nil {
			return fmt.Errorf("unparseable patch layer: %w", err)
		}
	}
	found := false
	for i := range entries {
		if entries[i]["id"] == entryID {
			entries[i]["config"] = cfg
			found = true
			break
		}
	}
	if !found {
		entries = append(entries, map[string]any{"id": entryID, "config": cfg})
	}
	encoded, err := yaml.Marshal(entries)
	if err != nil {
		return fmt.Errorf("encode patch layer failed")
	}
	payload := base64.StdEncoding.EncodeToString(encoded)
	write := []string{"sh", "-c", dshProfileDirShell + `; printf %s "$1" | base64 -d > "$D/cordis.patch.yml"`, "--", payload}
	if _, stderr, exit, err := eb.Exec(ctx, name, write, dshPluginsExecTimeout); err != nil || exit != 0 {
		return fmt.Errorf("write patch layer failed: %s", stderr)
	}
	if h.store == nil {
		return fmt.Errorf("config store unavailable")
	}
	if err := h.store.PutObject(ctx, "agents/"+name+"/runtime/dsh/profile-patch.yml", encoded); err != nil {
		return fmt.Errorf("persist patch layer failed: %v", err)
	}
	return nil
}
