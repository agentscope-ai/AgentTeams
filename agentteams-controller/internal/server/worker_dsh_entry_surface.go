package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"sort"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"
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
//     names, types/defaults, required fields, apply kind, and per-field schema
//     metadata (enum/union/bounds/nullability/description/pattern and nested
//     object/array structure), plus the inventory hash the surface identity
//     carries.
//   - PUT  /api/v1/workers/{name}/dsh-config-surface {id, config} validates
//     the entry is schemaful and not protected, the config keys are declared
//     fields of the entry schema (credential fields excluded), and the value
//     satisfies the entry schema's required/enum/bounds/nullable/union rules;
//     it then writes the loader patch entry {id, config} into the profile
//     cordis.patch.yml plus its OSS copy
//     (agents/<worker>/runtime/dsh/profile-patch.yml).
//
// Apply kind: the DSH Matrix bridge re-pulls runtime.yaml from shared storage
// and spawns a new `dsh --profile headless` process for every turn (see
// deepseek-harness scripts/matrix_bridge.py refresh_runtime_config/run_dsh).
// The loader reads the profile's cordis.patch.yml at process start, so an
// entry-config write is consumed by the next DSH process (next-turn), not by
// a container restart. Surface entries and the PUT response therefore report
// applies=next-turn/restartRequired=false. Only settings injected through the
// container environment by the Worker spec (model.maxTokens, model.wire and
// runtime.turnTimeoutSeconds on runtimes that declare them) remain
// restart-bound; this entry surface does not write those.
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

// dshEntryFieldTypes maps an entry's schema field name to its non-null JSON
// type ("integer", "number", "string", "boolean", "array", or "object").
type dshEntryFieldTypes map[string]string

// dshEntrySchemaFields reads the field names (and JSON types) from a configN
// definition. The DSH dump wraps the object branch in anyOf (the other branch
// is the loader expression escape); a field may itself be anyOf with a
// nullable branch or an enum encoded as const branches. dshSchemaPlainType
// resolves those to the non-null type, so nullable enum fields are writable.
// Only a field with no plain type anywhere (e.g. deprecated anyOf [{}, $ref])
// is skipped: it cannot be rendered or validated.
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
		if t == "" {
			continue
		}
		fields = append(fields, name)
		types[name] = t
	}
	sort.Strings(fields)
	return fields, types
}

func dshEntrySchemaProperties(def map[string]any) map[string]any {
	branch := dshEntrySchemaObjectBranch(def)
	if branch == nil {
		return nil
	}
	props, _ := branch["properties"].(map[string]any)
	if len(props) == 0 {
		return nil
	}
	return props
}

// dshEntrySchemaObjectBranch returns the object branch of a configN
// definition (the DSH dump wraps it in anyOf with the loader-expression
// escape). It is the branch whose required list applies to the entry config.
func dshEntrySchemaObjectBranch(def map[string]any) map[string]any {
	if def == nil {
		return nil
	}
	if branches, ok := def["anyOf"].([]any); ok {
		for _, raw := range branches {
			if branch, ok := raw.(map[string]any); ok {
				if props, ok := branch["properties"].(map[string]any); ok && len(props) > 0 {
					return branch
				}
			}
		}
	}
	if props, ok := def["properties"].(map[string]any); ok && len(props) > 0 {
		return def
	}
	return nil
}

// dshEntrySchemaRequired returns the entry object's required field names,
// sorted, restricted to fields that are actually exposed on the surface (a
// credential field is never named, and a field with no plain type cannot be
// supplied). The schema's required list is the whole-object requirement: the
// loader patch replaces the entry config wholesale, so a required field must
// be present in the PUT payload.
func dshEntrySchemaRequired(def map[string]any) []string {
	branch := dshEntrySchemaObjectBranch(def)
	if branch == nil {
		return nil
	}
	raw, _ := branch["required"].([]any)
	if len(raw) == 0 {
		return nil
	}
	fields, _ := dshEntrySchemaFields(def)
	exposed := make(map[string]bool, len(fields))
	for _, field := range fields {
		exposed[field] = true
	}
	required := make([]string, 0, len(raw))
	for _, item := range raw {
		name, ok := item.(string)
		if !ok || !exposed[name] {
			continue
		}
		required = append(required, name)
	}
	sort.Strings(required)
	return required
}

// dshSchemaPlainType returns the first non-null plain JSON type a schema node
// accepts. Nullable unions (anyOf with a null branch, or type arrays) resolve
// to their non-null branch; const/enum unions (which DSH emits without an
// explicit "type", e.g. approval.policy / sandbox-policy.mode /
// llm-deepseek.thinking) resolve to the JSON type of their values. A node with
// no plain type at all returns "".
func dshSchemaPlainType(node map[string]any) string {
	if t, ok := node["type"].(string); ok && t != "" && t != "null" {
		return t
	}
	if list, ok := node["type"].([]any); ok {
		for _, item := range list {
			if s, ok := item.(string); ok && s != "" && s != "null" {
				return s
			}
		}
	}
	if value, ok := node["const"]; ok {
		if t := dshSchemaValueType(value); t != "" {
			return t
		}
	}
	if list, ok := node["enum"].([]any); ok {
		for _, value := range list {
			if t := dshSchemaValueType(value); t != "" {
				return t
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

// dshSchemaValueType maps a JSON Schema const/enum value (decoded through
// encoding/json) to the surface's plain JSON type. null carries no type.
func dshSchemaValueType(value any) string {
	switch value.(type) {
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return "number"
	}
	return ""
}

func dshSchemaFieldDefault(node map[string]any) (any, bool) {
	if v, ok := node["default"]; ok {
		return v, true
	}
	return nil, false
}

// dshEntryFieldMeta is the additive per-field schema metadata for the DSH
// dynamic entry surface. It copies the constraints the worker's own dump
// actually carries instead of a hand-maintained list:
//
//   - type / nullable / required / description / pattern
//   - enum (const/enum unions such as approval.policy or llm-deepseek.thinking)
//   - minimum / maximum / exclusiveMinimum / exclusiveMaximum
//   - union (mixed or multi-branch schemas, e.g. tool-subagent.maxDepth
//     integer | "provider-managed"); each branch is itself a field metadata
//     object so its type/const/bounds travel with it
//   - properties / items / additionalProperties for nested object and array
//     schemas (e.g. llm-pi-ai.providers.*.api's enum)
//
// JSON keys match JSON Schema spelling (camelCase for the schema-derived
// constraints) and are additive to the existing fields/types/defaults maps.
type dshEntryFieldMeta struct {
	Type                 string                        `json:"type,omitempty"`
	Const                any                           `json:"const,omitempty"`
	Enum                 []any                         `json:"enum,omitempty"`
	Union                []*dshEntryFieldMeta          `json:"union,omitempty"`
	Minimum              *float64                      `json:"minimum,omitempty"`
	Maximum              *float64                      `json:"maximum,omitempty"`
	ExclusiveMinimum     *float64                      `json:"exclusiveMinimum,omitempty"`
	ExclusiveMaximum     *float64                      `json:"exclusiveMaximum,omitempty"`
	Pattern              string                        `json:"pattern,omitempty"`
	Description          string                        `json:"description,omitempty"`
	Required             bool                          `json:"required,omitempty"`
	Nullable             bool                          `json:"nullable,omitempty"`
	Default              any                           `json:"default,omitempty"`
	Properties           map[string]*dshEntryFieldMeta `json:"properties,omitempty"`
	Items                *dshEntryFieldMeta            `json:"items,omitempty"`
	AdditionalProperties *dshEntryFieldMeta            `json:"additionalProperties,omitempty"`
}

// dshSchemaBranches flattens a schema node's non-null anyOf branches, skipping
// the loader-expression escape ($ref) and pure-null branches. A leaf with no
// schema keyword (e.g. the deprecated anyOf [{}, $ref]) yields no branch.
func dshSchemaBranches(node map[string]any) []map[string]any {
	if node == nil {
		return nil
	}
	if _, isRef := node["$ref"]; isRef {
		return nil
	}
	if dshSchemaNullOnly(node) {
		return nil
	}
	if branches, ok := node["anyOf"].([]any); ok && len(branches) > 0 {
		out := make([]map[string]any, 0, len(branches))
		for _, raw := range branches {
			branch, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			out = append(out, dshSchemaBranches(branch)...)
		}
		return out
	}
	if dshSchemaHasKeywords(node) {
		return []map[string]any{node}
	}
	return nil
}

func dshSchemaNullOnly(node map[string]any) bool {
	if t, ok := node["type"].(string); ok && t == "null" {
		return true
	}
	if list, ok := node["type"].([]any); ok && len(list) > 0 {
		allNull := true
		for _, item := range list {
			if s, ok := item.(string); !ok || s != "null" {
				allNull = false
				break
			}
		}
		if allNull {
			return true
		}
	}
	if value, ok := node["const"]; ok && value == nil {
		return true
	}
	if list, ok := node["enum"].([]any); ok && len(list) > 0 {
		allNull := true
		for _, value := range list {
			if value != nil {
				allNull = false
				break
			}
		}
		if allNull {
			return true
		}
	}
	return false
}

func dshSchemaHasKeywords(node map[string]any) bool {
	for _, key := range []string{
		"type", "const", "enum", "properties", "additionalProperties", "items",
		"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "pattern",
		"required", "minLength", "maxLength", "minItems", "maxItems",
	} {
		if _, ok := node[key]; ok {
			return true
		}
	}
	return false
}

// dshSchemaNullable reports whether a node explicitly accepts null (a "null"
// type, a null branch in an anyOf, or a null const/enum value).
func dshSchemaNullable(node map[string]any) bool {
	if node == nil {
		return false
	}
	if _, isRef := node["$ref"]; isRef {
		return false
	}
	if t, ok := node["type"].(string); ok && t == "null" {
		return true
	}
	if list, ok := node["type"].([]any); ok {
		for _, item := range list {
			if s, ok := item.(string); ok && s == "null" {
				return true
			}
		}
	}
	if value, ok := node["const"]; ok && value == nil {
		return true
	}
	if list, ok := node["enum"].([]any); ok {
		for _, value := range list {
			if value == nil {
				return true
			}
		}
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		branches, _ := node[key].([]any)
		for _, raw := range branches {
			branch, ok := raw.(map[string]any)
			if ok && dshSchemaNullable(branch) {
				return true
			}
		}
	}
	return false
}

func dshSchemaIsLiteralBranch(branch map[string]any) bool {
	if _, ok := branch["const"]; ok {
		return true
	}
	if _, ok := branch["enum"]; ok {
		if _, ok := branch["properties"]; ok {
			return false
		}
		if _, ok := branch["additionalProperties"]; ok {
			return false
		}
		if _, ok := branch["items"]; ok {
			return false
		}
		return true
	}
	return false
}

func dshSchemaLiteralValues(branch map[string]any) []any {
	if value, ok := branch["const"]; ok {
		return []any{value}
	}
	if list, ok := branch["enum"].([]any); ok {
		return append([]any(nil), list...)
	}
	return nil
}

func dshSchemaFloatValue(node map[string]any, key string) *float64 {
	value, ok := node[key]
	if !ok {
		return nil
	}
	if f, ok := dshJSONNumber(value); ok {
		return &f
	}
	return nil
}

// dshSchemaFieldMetaFor builds the additive field metadata for one schema
// node: enum-only unions collapse to enum, everything else keeps type,
// nullable, bounds, required/description/pattern and nested structure, while
// a multi-branch schema also exposes each branch under union.
func dshSchemaFieldMetaFor(node map[string]any) *dshEntryFieldMeta {
	if node == nil {
		return nil
	}
	branches := dshSchemaBranches(node)
	if len(branches) == 0 {
		return nil
	}
	meta := &dshEntryFieldMeta{
		Type:     dshSchemaPlainType(node),
		Nullable: dshSchemaNullable(node),
	}
	if s, ok := node["description"].(string); ok {
		meta.Description = s
	}
	if s, ok := node["pattern"].(string); ok {
		meta.Pattern = s
	}
	if v, ok := node["default"]; ok {
		meta.Default = v
	}
	meta.Minimum = dshSchemaFloatValue(node, "minimum")
	meta.Maximum = dshSchemaFloatValue(node, "maximum")
	meta.ExclusiveMinimum = dshSchemaFloatValue(node, "exclusiveMinimum")
	meta.ExclusiveMaximum = dshSchemaFloatValue(node, "exclusiveMaximum")

	allLiteral := true
	literalValues := []any{}
	branchMetas := make([]*dshEntryFieldMeta, 0, len(branches))
	for _, branch := range branches {
		if dshSchemaIsLiteralBranch(branch) {
			literalValues = append(literalValues, dshSchemaLiteralValues(branch)...)
		} else {
			allLiteral = false
		}
		if bm := dshSchemaLeafMeta(branch); bm != nil {
			branchMetas = append(branchMetas, bm)
		}
	}
	if allLiteral {
		meta.Enum = dshSchemaDedupe(literalValues)
		for _, bm := range branchMetas {
			if meta.Description == "" {
				meta.Description = bm.Description
			}
			if meta.Pattern == "" {
				meta.Pattern = bm.Pattern
			}
			if meta.Default == nil && bm.Default != nil {
				meta.Default = bm.Default
			}
		}
		return meta
	}

	var structural *dshEntryFieldMeta
	for _, branch := range branches {
		if dshSchemaIsLiteralBranch(branch) {
			continue
		}
		bm := dshSchemaLeafMeta(branch)
		if bm == nil {
			continue
		}
		if structural == nil {
			structural = bm
		} else {
			structural = dshSchemaMergeMeta(structural, bm)
		}
	}
	if structural == nil {
		return meta
	}
	if structural.Type == "" {
		structural.Type = meta.Type
	}
	structural.Nullable = structural.Nullable || meta.Nullable
	if structural.Description == "" {
		structural.Description = meta.Description
	}
	if structural.Pattern == "" {
		structural.Pattern = meta.Pattern
	}
	if structural.Default == nil && meta.Default != nil {
		structural.Default = meta.Default
	}
	if len(branches) > 1 {
		structural.Union = branchMetas
	}
	return structural
}

// dshSchemaLeafMeta extracts one flattened, non-null schema branch.
func dshSchemaLeafMeta(branch map[string]any) *dshEntryFieldMeta {
	if branch == nil {
		return nil
	}
	meta := &dshEntryFieldMeta{
		Type:     dshSchemaPlainType(branch),
		Nullable: dshSchemaNullable(branch),
	}
	if value, ok := branch["const"]; ok {
		meta.Const = value
	}
	if list, ok := branch["enum"].([]any); ok {
		meta.Enum = append([]any(nil), list...)
	}
	if s, ok := branch["description"].(string); ok {
		meta.Description = s
	}
	if s, ok := branch["pattern"].(string); ok {
		meta.Pattern = s
	}
	if value, ok := branch["default"]; ok {
		meta.Default = value
	}
	meta.Minimum = dshSchemaFloatValue(branch, "minimum")
	meta.Maximum = dshSchemaFloatValue(branch, "maximum")
	meta.ExclusiveMinimum = dshSchemaFloatValue(branch, "exclusiveMinimum")
	meta.ExclusiveMaximum = dshSchemaFloatValue(branch, "exclusiveMaximum")

	if props, ok := branch["properties"].(map[string]any); ok && len(props) > 0 {
		required := map[string]bool{}
		if list, ok := branch["required"].([]any); ok {
			for _, item := range list {
				if name, ok := item.(string); ok {
					required[name] = true
				}
			}
		}
		children := make(map[string]*dshEntryFieldMeta, len(props))
		for name, raw := range props {
			if name == "" || dshEntryCredentialFields[name] {
				continue
			}
			childNode, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			child := dshSchemaFieldMetaFor(childNode)
			if child == nil {
				continue
			}
			child.Required = required[name]
			children[name] = child
		}
		if len(children) > 0 {
			meta.Properties = children
		}
	}
	if items, ok := branch["items"].(map[string]any); ok {
		meta.Items = dshSchemaFieldMetaFor(items)
	}
	if additional, ok := branch["additionalProperties"].(map[string]any); ok {
		meta.AdditionalProperties = dshSchemaFieldMetaFor(additional)
	}
	return meta
}

// dshSchemaMergeMeta combines metadata from two alternative schema branches.
// Bounds are relaxed to the union, enums are merged, required is kept only
// when every branch requires the field, and nested structures merge
// recursively. Validation uses the branch-level union, so this merged view is
// advisory metadata for renderers.
func dshSchemaMergeMeta(a, b *dshEntryFieldMeta) *dshEntryFieldMeta {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	out := *a
	if out.Type == "" {
		out.Type = b.Type
	}
	out.Nullable = out.Nullable || b.Nullable
	out.Required = out.Required && b.Required
	out.Const = nil
	if a.Const != nil && b.Const != nil && dshJSONEqual(a.Const, b.Const) {
		out.Const = a.Const
	}
	if a.Enum != nil && b.Enum != nil {
		out.Enum = dshSchemaDedupe(append(append([]any(nil), a.Enum...), b.Enum...))
	} else {
		out.Enum = nil
	}
	out.Minimum = dshFloatPtrMin(a.Minimum, b.Minimum)
	out.Maximum = dshFloatPtrMax(a.Maximum, b.Maximum)
	out.ExclusiveMinimum = dshFloatPtrMin(a.ExclusiveMinimum, b.ExclusiveMinimum)
	out.ExclusiveMaximum = dshFloatPtrMax(a.ExclusiveMaximum, b.ExclusiveMaximum)
	if out.Pattern == "" {
		out.Pattern = b.Pattern
	}
	if out.Description == "" {
		out.Description = b.Description
	}
	if out.Default == nil {
		out.Default = b.Default
	}
	if out.Properties == nil && b.Properties == nil {
		out.Properties = nil
	} else {
		merged := make(map[string]*dshEntryFieldMeta, len(out.Properties)+len(b.Properties))
		for name, child := range out.Properties {
			merged[name] = child
		}
		for name, child := range b.Properties {
			if existing, ok := merged[name]; ok {
				merged[name] = dshSchemaMergeMeta(existing, child)
			} else {
				// A property present in only one alternative is still part
				// of the merged view, but it cannot be required.
				copyChild := *child
				copyChild.Required = false
				merged[name] = &copyChild
			}
		}
		// Properties present in only one branch are not required overall.
		for name, child := range merged {
			if _, inA := a.Properties[name]; !inA {
				copyChild := *child
				copyChild.Required = false
				merged[name] = &copyChild
			} else if _, inB := b.Properties[name]; !inB {
				copyChild := *child
				copyChild.Required = false
				merged[name] = &copyChild
			}
		}
		out.Properties = merged
	}
	out.Items = dshSchemaMergeOptional(out.Items, b.Items)
	out.AdditionalProperties = dshSchemaMergeOptional(out.AdditionalProperties, b.AdditionalProperties)
	out.Union = append(append([]*dshEntryFieldMeta(nil), out.Union...), b.Union...)
	return &out
}

func dshSchemaMergeOptional(a, b *dshEntryFieldMeta) *dshEntryFieldMeta {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return dshSchemaMergeMeta(a, b)
}

func dshSchemaDedupe(values []any) []any {
	if len(values) == 0 {
		return nil
	}
	out := make([]any, 0, len(values))
	for _, value := range values {
		duplicate := false
		for _, seen := range out {
			if dshJSONEqual(seen, value) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			out = append(out, value)
		}
	}
	return out
}

func dshJSONNumber(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int8:
		return float64(v), true
	case int16:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint:
		return float64(v), true
	case uint8:
		return float64(v), true
	case uint16:
		return float64(v), true
	case uint32:
		return float64(v), true
	case uint64:
		return float64(v), true
	}
	return 0, false
}

func dshJSONEqual(a, b any) bool {
	if af, ok := dshJSONNumber(a); ok {
		if bf, ok := dshJSONNumber(b); ok {
			return af == bf
		}
	}
	return reflect.DeepEqual(a, b)
}

func dshFloatPtrMin(a, b *float64) *float64 {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if *b < *a {
		return b
	}
	return a
}

func dshFloatPtrMax(a, b *float64) *float64 {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if *b > *a {
		return b
	}
	return a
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
	ID        string                        `json:"id"`
	Name      string                        `json:"name"`
	Status    string                        `json:"status"`
	ConfigRef string                        `json:"config_ref,omitempty"`
	Writable  bool                          `json:"writable"`
	Fields    []string                      `json:"fields,omitempty"`
	Defaults  map[string]any                `json:"defaults,omitempty"`
	Types     dshEntryFieldTypes            `json:"types,omitempty"`
	Required  []string                      `json:"required,omitempty"`
	FieldMeta map[string]*dshEntryFieldMeta `json:"field_meta,omitempty"`
	Applies   runtimeconfig.Applies         `json:"applies,omitempty"`
}

// dshEntryConfigApplies is the apply contract for profile entry config.
// Every DSH worker turn spawns a fresh `dsh --profile headless` process and
// the loader reads cordis.patch.yml at process start, so an entry-config write
// takes effect on the next turn (next-turn), not on a container restart.
func dshEntryConfigApplies() runtimeconfig.Applies {
	return runtimeconfig.AppliesNextTurn
}

func dshEntryConfigRequiresRestart() bool {
	return dshEntryConfigApplies() == runtimeconfig.AppliesRestart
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
			def := inv.defFor(rec.ConfigRef)
			if props := dshEntrySchemaProperties(def); props != nil {
				fields, types := dshEntrySchemaFields(def)
				if len(fields) > 0 {
					row.Writable = true
					row.Fields = fields
					row.Applies = dshEntryConfigApplies()
					if len(types) > 0 {
						row.Types = types
					}
					required := dshEntrySchemaRequired(def)
					if len(required) > 0 {
						row.Required = required
					}
					requiredSet := make(map[string]bool, len(required))
					for _, field := range required {
						requiredSet[field] = true
					}
					defaults := map[string]any{}
					meta := map[string]*dshEntryFieldMeta{}
					for _, field := range fields {
						if node, ok := props[field].(map[string]any); ok {
							if def, ok := dshSchemaFieldDefault(node); ok {
								defaults[field] = def
							}
							if fieldMeta := dshSchemaFieldMetaFor(node); fieldMeta != nil {
								fieldMeta.Required = requiredSet[field]
								meta[field] = fieldMeta
							}
						}
					}
					if len(defaults) > 0 {
						row.Defaults = defaults
					}
					if len(meta) > 0 {
						row.FieldMeta = meta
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
// non-credential field of that entry's own schema; required fields must be
// present; and every value must satisfy the field schema's type, enum,
// numeric bounds, nullable and union branches (nested object/array fields are
// validated recursively). The config replaces the entry's patch-layer config
// (merge is not supported: DSH's loader patch replaces the whole entry config).
// The response reports applies=next-turn/restartRequired=false because the
// next DSH process reads the written cordis.patch.yml.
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
	if !h.beginPatchWrite(name) {
		httputil.WriteError(w, http.StatusConflict, "a DSH plugin operation is already running for this worker")
		return
	}
	defer h.endPatchWrite(name)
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
	def := inv.defFor(rec.ConfigRef)
	fields, types := dshEntrySchemaFields(def)
	allowed := map[string]bool{}
	for _, field := range fields {
		allowed[field] = true
	}
	props := dshEntrySchemaProperties(def)
	fieldMeta := map[string]*dshEntryFieldMeta{}
	for _, field := range fields {
		if node, ok := props[field].(map[string]any); ok {
			if meta := dshSchemaFieldMetaFor(node); meta != nil {
				fieldMeta[field] = meta
			}
		}
	}
	keys := make([]string, 0, len(req.Config))
	for key := range req.Config {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if dshEntryCredentialFields[key] {
			httputil.WriteError(w, http.StatusUnprocessableEntity, "credential field is not writable through this surface: "+key)
			return
		}
		if !allowed[key] {
			httputil.WriteError(w, http.StatusUnprocessableEntity, "unknown field for entry "+req.ID+": "+key)
			return
		}
	}
	for _, field := range dshEntrySchemaRequired(def) {
		if _, present := req.Config[field]; !present {
			httputil.WriteError(w, http.StatusUnprocessableEntity, "field "+field+": required field is missing")
			return
		}
	}
	for _, key := range keys {
		value := req.Config[key]
		if meta := fieldMeta[key]; meta != nil {
			if verr := dshValidateFieldValue(value, meta, key); verr != nil {
				httputil.WriteError(w, http.StatusUnprocessableEntity, verr.Error())
				return
			}
			continue
		}
		if want := types[key]; want != "" && !dshValueMatchesType(value, want) {
			httputil.WriteError(w, http.StatusUnprocessableEntity, "field "+key+": expected "+want)
			return
		}
	}
	if err := h.upsertDshPatchEntry(r.Context(), eb, name, req.ID, req.Config); err != nil {
		httputil.WriteError(w, http.StatusBadGateway, err.Error())
		return
	}
	if h.audit != nil {
		h.auditDshPluginsWrite(r.Context(), name, "entry_config", req.ID, authpkg.CallerFromContext(r.Context()))
	}
	writeDshPluginsJSON(w, http.StatusOK, map[string]any{
		"ok": true, "entry": req.ID,
		"applies":         string(dshEntryConfigApplies()),
		"restartRequired": dshEntryConfigRequiresRestart(),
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
		f, ok := dshJSONNumber(value)
		return ok && f == math.Trunc(f)
	case "number":
		_, ok := dshJSONNumber(value)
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

// dshEntryFieldError is a validation failure with the field path and the
// schema reason; its message is the 422 body message.
type dshEntryFieldError struct {
	Path   string
	Reason string
}

func (e *dshEntryFieldError) Error() string {
	return "field " + e.Path + ": " + e.Reason
}

// dshValidateFieldValue validates one config value against the field metadata
// derived from the entry schema. Union branches are tried independently, so
// an integer-or-"provider-managed" field accepts both and rejects anything
// else; enum, numeric bounds, nullable/required and nested object/array
// constraints follow the same schema-derived metadata.
func dshValidateFieldValue(value any, meta *dshEntryFieldMeta, path string) *dshEntryFieldError {
	if meta == nil {
		return nil
	}
	if value == nil {
		if meta.Nullable {
			return nil
		}
		return &dshEntryFieldError{Path: path, Reason: "null is not allowed (field is not nullable)"}
	}
	if len(meta.Union) > 0 {
		summaries := make([]string, 0, len(meta.Union))
		for _, branch := range meta.Union {
			if branch == nil {
				continue
			}
			summaries = append(summaries, dshFieldMetaSummary(branch))
			if err := dshValidateFieldValue(value, branch, path); err != nil {
				continue
			} else {
				return nil
			}
		}
		return &dshEntryFieldError{
			Path: path,
			Reason: fmt.Sprintf("value %s does not match any allowed form: %s",
				dshJSONValueLabel(value), strings.Join(summaries, " | ")),
		}
	}
	if len(meta.Enum) > 0 {
		found := false
		for _, candidate := range meta.Enum {
			if dshJSONEqual(value, candidate) {
				found = true
				break
			}
		}
		if !found {
			return &dshEntryFieldError{
				Path: path,
				Reason: fmt.Sprintf("value %s must be one of %s",
					dshJSONValueLabel(value), dshJSONValueLabel(meta.Enum)),
			}
		}
	}
	if meta.Const != nil && !dshJSONEqual(value, meta.Const) {
		return &dshEntryFieldError{
			Path: path,
			Reason: fmt.Sprintf("value %s must be %s",
				dshJSONValueLabel(value), dshJSONValueLabel(meta.Const)),
		}
	}
	if meta.Type != "" && !dshValueMatchesType(value, meta.Type) {
		return &dshEntryFieldError{
			Path:   path,
			Reason: fmt.Sprintf("expected %s, got %s", meta.Type, dshJSONTypeName(value)),
		}
	}
	if num, ok := dshJSONNumber(value); ok {
		if meta.Minimum != nil && num < *meta.Minimum {
			return &dshEntryFieldError{
				Path:   path,
				Reason: fmt.Sprintf("value %s must be >= %v", dshJSONValueLabel(value), *meta.Minimum),
			}
		}
		if meta.Maximum != nil && num > *meta.Maximum {
			return &dshEntryFieldError{
				Path:   path,
				Reason: fmt.Sprintf("value %s must be <= %v", dshJSONValueLabel(value), *meta.Maximum),
			}
		}
		if meta.ExclusiveMinimum != nil && num <= *meta.ExclusiveMinimum {
			return &dshEntryFieldError{
				Path:   path,
				Reason: fmt.Sprintf("value %s must be > %v", dshJSONValueLabel(value), *meta.ExclusiveMinimum),
			}
		}
		if meta.ExclusiveMaximum != nil && num >= *meta.ExclusiveMaximum {
			return &dshEntryFieldError{
				Path:   path,
				Reason: fmt.Sprintf("value %s must be < %v", dshJSONValueLabel(value), *meta.ExclusiveMaximum),
			}
		}
	}
	if obj, ok := value.(map[string]any); ok {
		objKeys := make([]string, 0, len(obj))
		for name := range obj {
			objKeys = append(objKeys, name)
		}
		sort.Strings(objKeys)
		for _, name := range objKeys {
			if dshEntryCredentialFields[name] {
				return &dshEntryFieldError{
					Path:   path + "." + name,
					Reason: "credential field is not writable through this surface",
				}
			}
		}
		names := make([]string, 0, len(meta.Properties))
		for name := range meta.Properties {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			child := meta.Properties[name]
			if child == nil {
				continue
			}
			if _, present := obj[name]; !present {
				if child.Required {
					return &dshEntryFieldError{Path: path + "." + name, Reason: "required field is missing"}
				}
				continue
			}
		}
		for _, name := range names {
			child := meta.Properties[name]
			val, present := obj[name]
			if !present || child == nil {
				continue
			}
			if err := dshValidateFieldValue(val, child, path+"."+name); err != nil {
				return err
			}
		}
		if meta.AdditionalProperties != nil {
			extra := make([]string, 0, len(obj))
			for name := range obj {
				if _, known := meta.Properties[name]; known {
					continue
				}
				extra = append(extra, name)
			}
			sort.Strings(extra)
			for _, name := range extra {
				if err := dshValidateFieldValue(obj[name], meta.AdditionalProperties, path+"."+name); err != nil {
					return err
				}
			}
		}
	}
	if list, ok := value.([]any); ok && meta.Items != nil {
		for i, item := range list {
			if err := dshValidateFieldValue(item, meta.Items, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func dshJSONTypeName(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	}
	if _, ok := dshJSONNumber(value); ok {
		return "number"
	}
	return fmt.Sprintf("%T", value)
}

func dshJSONValueLabel(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("%v", value)
	}
	if len(raw) > 120 {
		return string(raw[:120]) + "…"
	}
	return string(raw)
}

func dshFieldMetaSummary(meta *dshEntryFieldMeta) string {
	if meta.Const != nil {
		return dshJSONValueLabel(meta.Const)
	}
	if meta.Type != "" {
		if meta.Minimum != nil || meta.Maximum != nil {
			return fmt.Sprintf("%s (%s)", meta.Type, dshBoundsSummary(meta))
		}
		return meta.Type
	}
	if len(meta.Enum) > 0 {
		return dshJSONValueLabel(meta.Enum)
	}
	return "value"
}

func dshBoundsSummary(meta *dshEntryFieldMeta) string {
	parts := []string{}
	if meta.Minimum != nil {
		parts = append(parts, fmt.Sprintf(">= %v", *meta.Minimum))
	}
	if meta.Maximum != nil {
		parts = append(parts, fmt.Sprintf("<= %v", *meta.Maximum))
	}
	if meta.ExclusiveMinimum != nil {
		parts = append(parts, fmt.Sprintf("> %v", *meta.ExclusiveMinimum))
	}
	if meta.ExclusiveMaximum != nil {
		parts = append(parts, fmt.Sprintf("< %v", *meta.ExclusiveMaximum))
	}
	return strings.Join(parts, ", ")
}
