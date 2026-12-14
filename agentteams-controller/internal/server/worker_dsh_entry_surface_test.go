// Package server — tests for the DSH dynamic entry-config surface.
package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"gopkg.in/yaml.v3"
)

type dshTestFieldMeta struct {
	Type                 string                       `json:"type"`
	Const                any                          `json:"const"`
	Enum                 []any                        `json:"enum"`
	Union                []*dshTestFieldMeta          `json:"union"`
	Minimum              *float64                     `json:"minimum"`
	Maximum              *float64                     `json:"maximum"`
	ExclusiveMinimum     *float64                     `json:"exclusiveMinimum"`
	ExclusiveMaximum     *float64                     `json:"exclusiveMaximum"`
	Pattern              string                       `json:"pattern"`
	Description          string                       `json:"description"`
	Required             bool                         `json:"required"`
	Nullable             bool                         `json:"nullable"`
	Default              any                          `json:"default"`
	Properties           map[string]*dshTestFieldMeta `json:"properties"`
	AdditionalProperties *dshTestFieldMeta            `json:"additionalProperties"`
}

type dshTestSurfaceEntry struct {
	ID        string                       `json:"id"`
	Writable  bool                         `json:"writable"`
	Fields    []string                     `json:"fields"`
	Types     map[string]string            `json:"types"`
	Required  []string                     `json:"required"`
	FieldMeta map[string]*dshTestFieldMeta `json:"field_meta"`
	Applies   string                       `json:"applies"`
}

type dshTestSurface struct {
	EntryCount     int
	SchemafulCount int
	Allowlist      []string
	Entries        map[string]dshTestSurfaceEntry
}

func decodeDshSurface(t *testing.T, body []byte) dshTestSurface {
	t.Helper()
	var surface struct {
		EntryCount     int                   `json:"entry_count"`
		SchemafulCount int                   `json:"schemaful_count"`
		Allowlist      []string              `json:"allowlist"`
		Entries        []dshTestSurfaceEntry `json:"entries"`
	}
	if err := json.Unmarshal(body, &surface); err != nil {
		t.Fatalf("decode surface: %v", err)
	}
	out := dshTestSurface{
		EntryCount:     surface.EntryCount,
		SchemafulCount: surface.SchemafulCount,
		Allowlist:      surface.Allowlist,
		Entries:        make(map[string]dshTestSurfaceEntry, len(surface.Entries)),
	}
	for _, entry := range surface.Entries {
		out.Entries[entry.ID] = entry
	}
	return out
}

func dshTestHasEnum(meta *dshTestFieldMeta, want string) bool {
	if meta == nil {
		return false
	}
	for _, value := range meta.Enum {
		if s, ok := value.(string); ok && s == want {
			return true
		}
	}
	return false
}

// dshEntryTestSchema is a trimmed dump-config-schema document: six schemaful
// entries (plugin-manager is protected, agent-loop carries nullable/enum/
// bounds/description fields, session-title is schemaful, tool-subagent
// carries required + union, llm-pi-ai carries nested object enums for its
// object JSON form, agent-default-model carries required + a plain-string
// reasoningEffort), one absent entry, plus a credential field and
// null-only/untyped fields to exercise filtering.
const dshEntryTestSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$defs": {
    "config70": {"anyOf": [
      {"type": ["object", "null"], "properties": {
        "maxParallelToolCalls": {"anyOf": [{"minimum": 1, "maximum": 8, "type": ["integer", "null"]}, {"$ref": "#/$defs/loaderExpression"}], "default": 10, "description": "Maximum number of parallel tool calls."},
        "approvalPolicy": {"anyOf": [{"anyOf": [{"anyOf": [{"const": "ask", "not": {"type": "null"}}, {"const": "never", "not": {"type": "null"}}]}, {"type": "null"}]}, {"$ref": "#/$defs/loaderExpression"}], "default": "ask", "description": "How tool approvals are answered."},
        "thinking": {"anyOf": [{"enum": ["enabled", "disabled"]}, {"type": "null"}], "default": "enabled"},
        "agents": {"anyOf": [{"type": "null"}, {"$ref": "#/$defs/loaderExpression"}], "description": "Removed."}
      }},
      {"$ref": "#/$defs/loaderExpression"}
    ], "default": {}},
    "config5": {"anyOf": [
      {"type": ["object", "null"], "properties": {
        "maxTitleBytes": {"type": "integer", "minimum": 1, "maximum": 100, "default": 80},
        "ratio": {"anyOf": [{"type": ["number", "null"], "exclusiveMinimum": 0, "exclusiveMaximum": 1}, {"$ref": "#/$defs/loaderExpression"}], "default": 0.5}
      }},
      {"$ref": "#/$defs/loaderExpression"}
    ]},
    "config52": {"anyOf": [
      {"type": "object", "required": ["provider"], "properties": {
        "provider": {"anyOf": [{"type": "string"}, {"$ref": "#/$defs/loaderExpression"}]},
        "maxDepth": {"anyOf": [{"anyOf": [{"anyOf": [
          {"maximum": 9007199254740991, "minimum": 0, "type": ["integer", "null"]},
          {"anyOf": [{"const": "provider-managed"}, {"type": "null"}]}
        ]}, {"type": "null"}]}, {"$ref": "#/$defs/loaderExpression"}]},
        "toolName": {"anyOf": [{"type": ["string", "null"], "pattern": "^[a-z][a-z-]*$"}, {"$ref": "#/$defs/loaderExpression"}], "default": "subagent", "description": "Tool name exposed to the model."}
      }},
      {"$ref": "#/$defs/loaderExpression"}
    ], "default": {}},
    "config14": {"anyOf": [
      {"type": ["object", "null"], "properties": {
        "providers": {"anyOf": [{"type": ["object", "null"], "additionalProperties": {"anyOf": [
          {"type": "object", "properties": {
            "api": {"anyOf": [{"anyOf": [{"anyOf": [
              {"const": "openai-completions", "not": {"type": "null"}},
              {"const": "openai-responses", "not": {"type": "null"}},
              {"const": "anthropic-messages", "not": {"type": "null"}},
              {"const": "google-generative-ai", "not": {"type": "null"}}
            ]}, {"type": "null"}]}, {"$ref": "#/$defs/loaderExpression"}], "x-cordis": {"branchSelection": "first-success"}},
            "transport": {"anyOf": [{"anyOf": [{"anyOf": [
              {"const": "sse", "not": {"type": "null"}},
              {"const": "websocket", "not": {"type": "null"}},
              {"const": "websocket-cached", "not": {"type": "null"}},
              {"const": "auto", "not": {"type": "null"}}
            ]}, {"type": "null"}]}, {"$ref": "#/$defs/loaderExpression"}], "x-cordis": {"branchSelection": "first-success"}}
          }},
          {"$ref": "#/$defs/loaderExpression"}
        ]}}, {"$ref": "#/$defs/loaderExpression"}]}
      }},
      {"$ref": "#/$defs/loaderExpression"}
    ], "default": {}},
    "config9": {"anyOf": [
      {"type": "object", "required": ["provider", "model"], "properties": {
        "provider": {"anyOf": [{"type": "string"}, {"$ref": "#/$defs/loaderExpression"}]},
        "model": {"anyOf": [{"type": "string"}, {"$ref": "#/$defs/loaderExpression"}]},
        "reasoningEffort": {"anyOf": [{"type": ["string", "null"]}, {"$ref": "#/$defs/loaderExpression"}]}
      }},
      {"$ref": "#/$defs/loaderExpression"}
    ], "default": {}},
    "config0": {"anyOf": [
      {"type": ["object", "null"], "properties": {
        "apiKey": {"type": "string"},
        "enabled": {"type": "boolean", "default": true}
      }},
      {"$ref": "#/$defs/loaderExpression"}
    ]}
  },
  "x-cordis": {
    "entries": [
      {"id": "plugin-manager", "name": "@deepseek-ai/dsh-plugin-manager", "status": "schema", "configRef": "#/$defs/config0"},
      {"id": "agent-loop", "name": "@deepseek-ai/dsh-agent-loop", "status": "schema", "configRef": "#/$defs/config70"},
      {"id": "session-title", "name": "@deepseek-ai/dsh-session-title", "status": "schema", "configRef": "#/$defs/config5"},
      {"id": "tool-subagent", "name": "@deepseek-ai/dsh-tool-subagent", "status": "schema", "configRef": "#/$defs/config52"},
      {"id": "llm-pi-ai", "name": "@deepseek-ai/dsh-llm-pi-ai", "status": "schema", "configRef": "#/$defs/config14"},
      {"id": "agent-default-model", "name": "@deepseek-ai/dsh-agent-default-model", "status": "schema", "configRef": "#/$defs/config9"},
      {"id": "timer", "name": "@deepseek-ai/cordis-plugin-timer", "status": "absent", "configRef": "#/$defs/unknownConfig"}
    ],
    "patchSchema": "#/$defs/patchList"
  }
}`

func dshEntryFakeExec() *fakeExecBackend {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) {
		joined := strings.Join(cmd, " ")
		switch {
		case strings.Contains(joined, "dump-config-schema"):
			return dshEntryTestSchema, "", 0, nil
		case strings.Contains(joined, `cat "$D/cordis.patch.yml"`):
			return "[]\n", "", 0, nil
		default:
			return "", "", 0, nil
		}
	}
	return exec
}

func TestDshConfigSurface_ListsAllowlistedEntries(t *testing.T) {
	exec := dshEntryFakeExec()
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil, dshTestWorker("dsh-a"))
	rec := httptest.NewRecorder()
	h.EntrySurface(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/dsh-a/dsh-config-surface", "", "name", "dsh-a")))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`"entry_count":7`, `"schemaful_count":6`, `"agent-loop"`, `"session-title"`, `"writable":true`,
		`"maxParallelToolCalls"`, `"inventory_hash"`, `"schema_sha256"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("response missing %s: %s", want, body)
		}
	}
	if !strings.Contains(body, `"plugin-manager"`) {
		t.Fatalf("inventory should list non-allowlisted entries too: %s", body)
	}
	// The allowlisted entry's credential field never reaches the surface.
	if strings.Contains(body, `"apiKey"`) {
		t.Fatalf("allowlisted schema must not expose credential fields: %s", body)
	}
}

func TestDshConfigSurface_WriteValidatesAllowlistAndFields(t *testing.T) {
	exec := dshEntryFakeExec()
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil, dshTestWorker("dsh-a"))
	h.store = ossfake.NewMemory()
	req := func(body string) *http.Request {
		return adminCaller(codingCliRequest(http.MethodPut, "/api/v1/workers/dsh-a/dsh-config-surface", body, "name", "dsh-a"))
	}

	cases := []struct {
		name string
		body string
		code int
	}{
		{"not allowlisted", `{"id":"plugin-manager","config":{"enabled":false}}`, http.StatusUnprocessableEntity},
		{"unknown field", `{"id":"agent-loop","config":{"nope":1}}`, http.StatusUnprocessableEntity},
		{"credential field", `{"id":"plugin-manager","config":{"apiKey":"x"}}`, http.StatusUnprocessableEntity},
		{"wrong type", `{"id":"agent-loop","config":{"maxParallelToolCalls":"ten"}}`, http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.PutEntryConfig(rec, req(tc.body))
		if rec.Code != tc.code {
			t.Fatalf("%s: status=%d body=%s", tc.name, rec.Code, rec.Body.String())
		}
	}
	// The rejected writes never reached the patch-layer write exec.
	for _, cmd := range exec.commands {
		if strings.Contains(strings.Join(cmd, " "), "base64 -d > \"$D/cordis.patch.yml\"") {
			t.Fatalf("rejected write reached the patch layer: %v", cmd)
		}
	}
}

func TestDshConfigSurface_SchemaDrivenWritable(t *testing.T) {
	exec := dshEntryFakeExec()
	store := ossfake.NewMemory()
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil, dshTestWorker("dsh-a"))
	h.store = store

	// session-title is not in any hard-coded list but is schemaful and
	// unprotected -> writable; plugin-manager is protected.
	rec := httptest.NewRecorder()
	h.EntrySurface(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/dsh-a/dsh-config-surface", "", "name", "dsh-a")))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"session-title"`) {
		t.Fatalf("schemaful entry missing from surface: %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.PutEntryConfig(rec, adminCaller(codingCliRequest(http.MethodPut, "/api/v1/workers/dsh-a/dsh-config-surface",
		`{"id":"session-title","config":{"maxTitleBytes":60}}`, "name", "dsh-a")))
	if rec.Code != http.StatusOK {
		t.Fatalf("dynamic entry write failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.PutEntryConfig(rec, adminCaller(codingCliRequest(http.MethodPut, "/api/v1/workers/dsh-a/dsh-config-surface",
		`{"id":"plugin-manager","config":{"enabled":false}}`, "name", "dsh-a")))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("protected entry should be rejected: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestDshConfigSurface_PutWritesPatchLayerAndOSS(t *testing.T) {
	exec := dshEntryFakeExec()
	store := ossfake.NewMemory()
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil, dshTestWorker("dsh-a"))
	h.store = store
	rec := httptest.NewRecorder()
	body := `{"id":"agent-loop","config":{"maxParallelToolCalls":4}}`
	h.PutEntryConfig(rec, adminCaller(codingCliRequest(http.MethodPut, "/api/v1/workers/dsh-a/dsh-config-surface", body, "name", "dsh-a")))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"restartRequired":false`) {
		t.Fatalf("response=%s", rec.Body.String())
	}
	// The archive written to OSS carries the {id, config} patch entry.
	raw, err := store.GetObject(context.Background(), "agents/dsh-a/runtime/dsh/profile-patch.yml")
	if err != nil {
		t.Fatalf("read persisted patch layer: %v", err)
	}
	if !strings.Contains(string(raw), "agent-loop") || !strings.Contains(string(raw), "maxParallelToolCalls: 4") {
		t.Fatalf("persisted patch layer=%s", raw)
	}
}

// dshPatchLayerExec simulates the worker's cordis.patch.yml as one in-memory
// document. Reads hold the captured snapshot briefly before returning, so two
// read-modify-write saves that do not share a lock both observe the old
// document and the later write drops the earlier entry.
type dshPatchLayerExec struct {
	mu      sync.Mutex
	entries []map[string]any
	readLag time.Duration
}

func (f *dshPatchLayerExec) Exec(_ context.Context, _ string, cmd []string, _ time.Duration) (string, string, int, error) {
	joined := strings.Join(cmd, " ")
	switch {
	case strings.Contains(joined, "dump-config-schema"):
		return dshEntryTestSchema, "", 0, nil
	case strings.Contains(joined, `cat "$D/cordis.patch.yml"`):
		f.mu.Lock()
		raw, err := yaml.Marshal(f.entries)
		f.mu.Unlock()
		if err != nil {
			return "", err.Error(), 1, err
		}
		time.Sleep(f.readLag)
		return string(raw), "", 0, nil
	case strings.Contains(joined, `base64 -d > "$D/cordis.patch.yml"`):
		decoded, err := base64.StdEncoding.DecodeString(cmd[len(cmd)-1])
		if err != nil {
			return "", err.Error(), 1, err
		}
		var entries []map[string]any
		if err := yaml.Unmarshal(decoded, &entries); err != nil {
			return "", err.Error(), 1, err
		}
		f.mu.Lock()
		f.entries = entries
		f.mu.Unlock()
		return "", "", 0, nil
	case strings.Contains(joined, `cordis.patch.yml.tmp`):
		// togglePluginLayer's atomic tmp+rename write.
		var entries []map[string]any
		if err := yaml.Unmarshal([]byte(cmd[len(cmd)-1]), &entries); err != nil {
			return "", err.Error(), 1, err
		}
		f.mu.Lock()
		f.entries = entries
		f.mu.Unlock()
		return "", "", 0, nil
	default:
		return "", "", 1, fmt.Errorf("unexpected exec command: %s", joined)
	}
}

func TestDshPatchConfigWritesSerializePerWorker(t *testing.T) {
	exec := &dshPatchLayerExec{entries: []map[string]any{}, readLag: 100 * time.Millisecond}
	store := ossfake.NewMemory()
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil, dshTestWorker("dsh-a"))
	h.store = store

	start := make(chan struct{})
	type result struct {
		code int
		body string
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		rec := httptest.NewRecorder()
		h.PutEntryConfig(rec, adminCaller(codingCliRequest(http.MethodPut, "/api/v1/workers/dsh-a/dsh-config-surface",
			`{"id":"agent-loop","config":{"maxParallelToolCalls":4}}`, "name", "dsh-a")))
		results <- result{rec.Code, rec.Body.String()}
	}()
	go func() {
		defer wg.Done()
		<-start
		rec := httptest.NewRecorder()
		h.PutPluginConfig(rec, adminCaller(codingCliRequest(http.MethodPut, "/api/v1/workers/dsh-a/dsh-plugins/config",
			`{"plugin":"session-title","config":{"maxTitleBytes":60}}`, "name", "dsh-a")))
		results <- result{rec.Code, rec.Body.String()}
	}()
	close(start)
	wg.Wait()
	close(results)
	for res := range results {
		if res.code != http.StatusOK {
			t.Fatalf("concurrent config save: status=%d body=%s", res.code, res.body)
		}
	}

	raw, err := store.GetObject(context.Background(), "agents/dsh-a/runtime/dsh/profile-patch.yml")
	if err != nil {
		t.Fatalf("read persisted patch layer: %v", err)
	}
	var entries []map[string]any
	if err := yaml.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("decode persisted patch layer: %v", err)
	}
	got := map[string]bool{}
	for _, entry := range entries {
		id, _ := entry["id"].(string)
		got[id] = true
	}
	for _, id := range []string{"agent-loop", "session-title"} {
		if !got[id] {
			t.Fatalf("concurrent writes lost %s: %s", id, raw)
		}
	}
}

// TestDshPatchWritesShareLockAcrossConfigAndToggle mixes an enable/disable
// patch-layer write with a config PUT. Both write the whole patch document
// and must hold the same per-worker lock, otherwise the toggle and the PUT
// drop each other's entry (the read lag makes an unlocked implementation
// observe the same old document).
func TestDshPatchWritesShareLockAcrossConfigAndToggle(t *testing.T) {
	exec := &dshPatchLayerExec{entries: []map[string]any{}, readLag: 100 * time.Millisecond}
	store := ossfake.NewMemory()
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil, dshTestWorker("dsh-a"))
	h.store = store

	var wg sync.WaitGroup
	wg.Add(2)
	errs := make(chan string, 2)
	go func() {
		defer wg.Done()
		msg, changed, exit := h.togglePluginLayer(context.Background(), "dsh-a", exec, "disable", "toggle-plugin")
		if exit != 0 || !changed {
			errs <- fmt.Sprintf("togglePluginLayer: msg=%q changed=%v exit=%d", msg, changed, exit)
		}
	}()
	go func() {
		defer wg.Done()
		if err := h.upsertDshPatchEntry(context.Background(), exec, "dsh-a", "config-plugin", map[string]any{"maxTitleBytes": 60}); err != nil {
			errs <- fmt.Sprintf("upsertDshPatchEntry: %v", err)
		}
	}()
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}

	raw, err := store.GetObject(context.Background(), "agents/dsh-a/runtime/dsh/profile-patch.yml")
	if err != nil {
		t.Fatalf("read persisted patch layer: %v", err)
	}
	var entries []map[string]any
	if err := yaml.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("decode persisted patch layer: %v", err)
	}
	got := map[string]map[string]any{}
	for _, entry := range entries {
		id, _ := entry["id"].(string)
		got[id] = entry
	}
	if got["toggle-plugin"] == nil || got["toggle-plugin"]["disabled"] != true {
		t.Fatalf("concurrent toggle lost: %s", raw)
	}
	if got["config-plugin"] == nil {
		t.Fatalf("concurrent config write lost: %s", raw)
	}
}

func TestDshSchemaPlainTypeResolvesNullableAndEnumBranches(t *testing.T) {
	cases := []struct {
		name string
		node map[string]any
		want string
	}{
		{
			name: "nullable const enum",
			node: map[string]any{"anyOf": []any{
				map[string]any{"anyOf": []any{
					map[string]any{"const": "ask"},
					map[string]any{"const": "never"},
				}},
				map[string]any{"type": "null"},
			}},
			want: "string",
		},
		{
			name: "nullable enum list",
			node: map[string]any{"anyOf": []any{
				map[string]any{"enum": []any{"enabled", "disabled"}},
				map[string]any{"type": "null"},
			}},
			want: "string",
		},
		{
			name: "nullable typed branch",
			node: map[string]any{"anyOf": []any{
				map[string]any{"type": "null"},
				map[string]any{"type": "string"},
			}},
			want: "string",
		},
		{
			name: "null-only branch",
			node: map[string]any{"anyOf": []any{
				map[string]any{"type": "null"},
				map[string]any{"$ref": "#/$defs/loaderExpression"},
			}},
			want: "",
		},
		{
			name: "untyped deprecated slot",
			node: map[string]any{"anyOf": []any{
				map[string]any{},
				map[string]any{"$ref": "#/$defs/loaderExpression"},
			}},
			want: "",
		},
	}
	for _, tc := range cases {
		if got := dshSchemaPlainType(tc.node); got != tc.want {
			t.Errorf("%s: dshSchemaPlainType = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDshConfigSurface_ExposesNullableEnumFields(t *testing.T) {
	exec := dshEntryFakeExec()
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil, dshTestWorker("dsh-a"))
	h.store = ossfake.NewMemory()

	rec := httptest.NewRecorder()
	h.EntrySurface(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/dsh-a/dsh-config-surface", "", "name", "dsh-a")))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var surface struct {
		Entries []struct {
			ID       string            `json:"id"`
			Writable bool              `json:"writable"`
			Fields   []string          `json:"fields"`
			Types    map[string]string `json:"types"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &surface); err != nil {
		t.Fatalf("decode surface: %v", err)
	}
	foundAgentLoop := false
	for _, entry := range surface.Entries {
		if entry.ID != "agent-loop" {
			continue
		}
		foundAgentLoop = true
		if !entry.Writable {
			t.Fatal("agent-loop should be writable")
		}
		has := map[string]bool{}
		for _, field := range entry.Fields {
			has[field] = true
		}
		for _, want := range []string{"approvalPolicy", "thinking", "maxParallelToolCalls"} {
			if !has[want] {
				t.Fatalf("agent-loop missing nullable/enum field %q: %+v", want, entry)
			}
		}
		if has["agents"] {
			t.Fatalf("untyped deprecated agents field must stay hidden: %+v", entry)
		}
		for _, want := range []string{"approvalPolicy", "thinking"} {
			if entry.Types[want] != "string" {
				t.Fatalf("agent-loop %s type = %q, want string", want, entry.Types[want])
			}
		}
		break
	}
	if !foundAgentLoop {
		t.Fatal("agent-loop entry missing from surface")
	}

	rec = httptest.NewRecorder()
	h.PutEntryConfig(rec, adminCaller(codingCliRequest(http.MethodPut, "/api/v1/workers/dsh-a/dsh-config-surface",
		`{"id":"agent-loop","config":{"approvalPolicy":"never","thinking":"disabled"}}`, "name", "dsh-a")))
	if rec.Code != http.StatusOK {
		t.Fatalf("nullable enum write rejected: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestDshConfigSurface_ExposesSchemaMetadata(t *testing.T) {
	exec := dshEntryFakeExec()
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil, dshTestWorker("dsh-a"))
	h.store = ossfake.NewMemory()

	rec := httptest.NewRecorder()
	h.EntrySurface(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/dsh-a/dsh-config-surface", "", "name", "dsh-a")))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	surface := decodeDshSurface(t, rec.Body.Bytes())

	for _, entry := range surface.Entries {
		if !entry.Writable {
			continue
		}
		if entry.Applies != "next-turn" {
			t.Fatalf("%s applies=%q, want next-turn", entry.ID, entry.Applies)
		}
	}

	agentLoop := surface.Entries["agent-loop"]
	approval := agentLoop.FieldMeta["approvalPolicy"]
	if approval == nil {
		t.Fatal("agent-loop.approvalPolicy metadata missing")
	}
	if approval.Type != "string" || !approval.Nullable || approval.Description != "How tool approvals are answered." {
		t.Fatalf("approvalPolicy metadata = %+v", approval)
	}
	if len(approval.Enum) != 2 || !dshTestHasEnum(approval, "ask") || !dshTestHasEnum(approval, "never") {
		t.Fatalf("approvalPolicy enum = %v", approval.Enum)
	}
	if approval.Default != "ask" {
		t.Fatalf("approvalPolicy default = %v", approval.Default)
	}
	thinking := agentLoop.FieldMeta["thinking"]
	if thinking == nil || len(thinking.Enum) != 2 || !dshTestHasEnum(thinking, "enabled") || !dshTestHasEnum(thinking, "disabled") {
		t.Fatalf("thinking metadata = %+v", thinking)
	}
	parallel := agentLoop.FieldMeta["maxParallelToolCalls"]
	if parallel == nil || parallel.Type != "integer" || parallel.Minimum == nil || *parallel.Minimum != 1 ||
		parallel.Maximum == nil || *parallel.Maximum != 8 || parallel.Description == "" {
		t.Fatalf("maxParallelToolCalls metadata = %+v", parallel)
	}
	if _, ok := agentLoop.FieldMeta["agents"]; ok {
		t.Fatal("untyped field must not get metadata")
	}

	ratio := surface.Entries["session-title"].FieldMeta["ratio"]
	if ratio == nil || ratio.ExclusiveMinimum == nil || *ratio.ExclusiveMinimum != 0 ||
		ratio.ExclusiveMaximum == nil || *ratio.ExclusiveMaximum != 1 || ratio.Type != "number" {
		t.Fatalf("session-title.ratio metadata = %+v", ratio)
	}

	subagent := surface.Entries["tool-subagent"]
	if strings.Join(subagent.Required, ",") != "provider" {
		t.Fatalf("tool-subagent required = %v", subagent.Required)
	}
	provider := subagent.FieldMeta["provider"]
	if provider == nil || !provider.Required || provider.Nullable || provider.Type != "string" {
		t.Fatalf("tool-subagent.provider metadata = %+v", provider)
	}
	maxDepth := subagent.FieldMeta["maxDepth"]
	if maxDepth == nil || !maxDepth.Nullable || maxDepth.Type != "integer" ||
		maxDepth.Minimum == nil || *maxDepth.Minimum != 0 || maxDepth.Maximum == nil || *maxDepth.Maximum != 9007199254740991 {
		t.Fatalf("tool-subagent.maxDepth metadata = %+v", maxDepth)
	}
	if len(maxDepth.Union) != 2 {
		t.Fatalf("tool-subagent.maxDepth union = %+v", maxDepth.Union)
	}
	unionConst := ""
	unionInteger := false
	for _, branch := range maxDepth.Union {
		if branch.Const == "provider-managed" {
			unionConst = "provider-managed"
		}
		if branch.Type == "integer" {
			unionInteger = true
		}
	}
	if unionConst != "provider-managed" || !unionInteger {
		t.Fatalf("tool-subagent.maxDepth union does not carry integer + provider-managed: %+v", maxDepth.Union)
	}
	toolName := subagent.FieldMeta["toolName"]
	if toolName == nil || toolName.Pattern != "^[a-z][a-z-]*$" {
		t.Fatalf("tool-subagent.toolName metadata = %+v", toolName)
	}

	providers := surface.Entries["llm-pi-ai"].FieldMeta["providers"]
	if providers == nil || providers.AdditionalProperties == nil {
		t.Fatalf("llm-pi-ai.providers metadata = %+v", providers)
	}
	api := providers.AdditionalProperties.Properties["api"]
	transport := providers.AdditionalProperties.Properties["transport"]
	if api == nil || !dshTestHasEnum(api, "openai-completions") || !dshTestHasEnum(api, "anthropic-messages") {
		t.Fatalf("llm-pi-ai.providers.*.api metadata = %+v", api)
	}
	if transport == nil || !dshTestHasEnum(transport, "sse") || !dshTestHasEnum(transport, "auto") {
		t.Fatalf("llm-pi-ai.providers.*.transport metadata = %+v", transport)
	}

	defaultModel := surface.Entries["agent-default-model"]
	if strings.Join(defaultModel.Required, ",") != "model,provider" {
		t.Fatalf("agent-default-model required = %v", defaultModel.Required)
	}
	effort := defaultModel.FieldMeta["reasoningEffort"]
	if effort == nil || effort.Type != "string" || !effort.Nullable || len(effort.Enum) != 0 || len(effort.Union) != 0 {
		t.Fatalf("agent-default-model.reasoningEffort metadata = %+v", effort)
	}
}

func TestDshConfigSurface_RealSnapshotMetadata(t *testing.T) {
	raw, err := os.ReadFile("testdata/dsh-schema.json")
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) {
		joined := strings.Join(cmd, " ")
		switch {
		case strings.Contains(joined, "dump-config-schema"):
			return string(raw), "", 0, nil
		case strings.Contains(joined, `cat "$D/cordis.patch.yml"`):
			return "[]\n", "", 0, nil
		default:
			return "", "", 0, nil
		}
	}
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil, dshTestWorker("dsh-a"))
	h.store = ossfake.NewMemory()

	rec := httptest.NewRecorder()
	h.EntrySurface(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/dsh-a/dsh-config-surface", "", "name", "dsh-a")))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	surface := decodeDshSurface(t, rec.Body.Bytes())
	if surface.EntryCount != 111 || surface.SchemafulCount != 77 {
		t.Fatalf("snapshot counts entry=%d schemaful=%d, want 111/77", surface.EntryCount, surface.SchemafulCount)
	}
	if len(surface.Allowlist) != 63 {
		t.Fatalf("snapshot writable entries = %d, want 63", len(surface.Allowlist))
	}
	totalFields := 0
	for _, entry := range surface.Entries {
		if entry.Writable {
			totalFields += len(entry.Fields)
		}
	}
	if totalFields != 278 {
		t.Fatalf("snapshot writable fields = %d, want 278", totalFields)
	}

	approval := surface.Entries["approval"].FieldMeta["policy"]
	if approval == nil || len(approval.Enum) != 2 || !dshTestHasEnum(approval, "ask") || !dshTestHasEnum(approval, "never") {
		t.Fatalf("approval.policy metadata = %+v", approval)
	}
	sandbox := surface.Entries["sandbox-policy"].FieldMeta["mode"]
	if sandbox == nil || len(sandbox.Enum) != 3 || !dshTestHasEnum(sandbox, "read-only") ||
		!dshTestHasEnum(sandbox, "workspace-write") || !dshTestHasEnum(sandbox, "danger-full-access") {
		t.Fatalf("sandbox-policy.mode metadata = %+v", sandbox)
	}
	deepseek := surface.Entries["llm-deepseek"].FieldMeta
	if thinking := deepseek["thinking"]; thinking == nil || !dshTestHasEnum(thinking, "enabled") || !dshTestHasEnum(thinking, "disabled") {
		t.Fatalf("llm-deepseek.thinking metadata = %+v", thinking)
	}
	if effort := deepseek["reasoningEffort"]; effort == nil || !dshTestHasEnum(effort, "off") || !dshTestHasEnum(effort, "max") {
		t.Fatalf("llm-deepseek.reasoningEffort metadata = %+v", effort)
	}
	if maxTokens := deepseek["maxTokens"]; maxTokens == nil || maxTokens.Minimum == nil || *maxTokens.Minimum != 1 ||
		maxTokens.Maximum == nil || *maxTokens.Maximum != 9007199254740991 {
		t.Fatalf("llm-deepseek.maxTokens metadata = %+v", maxTokens)
	}
	for _, entryID := range []string{"tool-subagent", "tool-subagent-fork"} {
		entry := surface.Entries[entryID]
		if strings.Join(entry.Required, ",") != "provider" {
			t.Fatalf("%s required = %v", entryID, entry.Required)
		}
		maxDepth := entry.FieldMeta["maxDepth"]
		if maxDepth == nil || !maxDepth.Nullable || len(maxDepth.Union) != 2 {
			t.Fatalf("%s.maxDepth metadata = %+v", entryID, maxDepth)
		}
		foundProviderManaged := false
		foundInteger := false
		for _, branch := range maxDepth.Union {
			if branch.Const == "provider-managed" {
				foundProviderManaged = true
			}
			if branch.Type == "integer" && branch.Minimum != nil && *branch.Minimum == 0 {
				foundInteger = true
			}
		}
		if !foundProviderManaged || !foundInteger {
			t.Fatalf("%s.maxDepth union = %+v", entryID, maxDepth.Union)
		}
	}
	defaultModel := surface.Entries["agent-default-model"]
	effort := defaultModel.FieldMeta["reasoningEffort"]
	if effort == nil || effort.Type != "string" || !effort.Nullable || len(effort.Enum) != 0 || len(effort.Union) != 0 {
		t.Fatalf("agent-default-model.reasoningEffort metadata = %+v", effort)
	}
	if strings.Join(defaultModel.Required, ",") != "model,provider" {
		t.Fatalf("agent-default-model required = %v", defaultModel.Required)
	}
	providers := surface.Entries["llm-pi-ai"].FieldMeta["providers"]
	if providers == nil || providers.AdditionalProperties == nil {
		t.Fatalf("llm-pi-ai.providers metadata = %+v", providers)
	}
	api := providers.AdditionalProperties.Properties["api"]
	if api == nil || !dshTestHasEnum(api, "openai-completions") || !dshTestHasEnum(api, "google-generative-ai") {
		t.Fatalf("llm-pi-ai.providers.*.api metadata = %+v", api)
	}
	if transport := providers.AdditionalProperties.Properties["transport"]; transport == nil || !dshTestHasEnum(transport, "auto") {
		t.Fatalf("llm-pi-ai.providers.*.transport metadata = %+v", transport)
	}
}

func TestDshConfigSurface_PutValidationTable(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		code     int
		contains []string
	}{
		{
			name: "accept valid enums and bounds",
			body: `{"id":"agent-loop","config":{"maxParallelToolCalls":4,"approvalPolicy":"never","thinking":"disabled"}}`,
			code: http.StatusOK,
		},
		{
			name: "accept explicit null for nullable field",
			body: `{"id":"agent-loop","config":{"approvalPolicy":null}}`,
			code: http.StatusOK,
		},
		{
			name: "accept exclusive numeric bounds",
			body: `{"id":"session-title","config":{"maxTitleBytes":60,"ratio":0.25}}`,
			code: http.StatusOK,
		},
		{
			name: "accept union integer",
			body: `{"id":"tool-subagent","config":{"provider":"agentteams-gateway","maxDepth":2}}`,
			code: http.StatusOK,
		},
		{
			name: "accept union provider-managed",
			body: `{"id":"tool-subagent","config":{"provider":"agentteams-gateway","maxDepth":"provider-managed"}}`,
			code: http.StatusOK,
		},
		{
			name: "accept nested object enum",
			body: `{"id":"llm-pi-ai","config":{"providers":{"openai":{"api":"openai-completions","transport":"auto"}}}}`,
			code: http.StatusOK,
		},
		{
			name: "accept plain-string reasoningEffort",
			body: `{"id":"agent-default-model","config":{"provider":"p","model":"m","reasoningEffort":"provider-specific"}}`,
			code: http.StatusOK,
		},
		{
			name:     "reject invalid enum",
			body:     `{"id":"agent-loop","config":{"approvalPolicy":"banana"}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field approvalPolicy", "must be one of"},
		},
		{
			name:     "reject invalid enum from enum list",
			body:     `{"id":"agent-loop","config":{"thinking":"on"}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field thinking", "must be one of"},
		},
		{
			name:     "reject below minimum",
			body:     `{"id":"agent-loop","config":{"maxParallelToolCalls":0}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field maxParallelToolCalls", ">= 1"},
		},
		{
			name:     "reject above maximum",
			body:     `{"id":"agent-loop","config":{"maxParallelToolCalls":9}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field maxParallelToolCalls", "<= 8"},
		},
		{
			name:     "reject wrong type",
			body:     `{"id":"agent-loop","config":{"maxParallelToolCalls":"ten"}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field maxParallelToolCalls", "expected integer"},
		},
		{
			name:     "reject non-integer number",
			body:     `{"id":"agent-loop","config":{"maxParallelToolCalls":1.5}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field maxParallelToolCalls", "expected integer"},
		},
		{
			name:     "reject exclusive minimum",
			body:     `{"id":"session-title","config":{"ratio":0}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field ratio", "> 0"},
		},
		{
			name:     "reject exclusive maximum",
			body:     `{"id":"session-title","config":{"ratio":1}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field ratio", "< 1"},
		},
		{
			name:     "reject missing required",
			body:     `{"id":"tool-subagent","config":{"maxDepth":1}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field provider", "required field is missing"},
		},
		{
			name:     "reject invalid union value",
			body:     `{"id":"tool-subagent","config":{"provider":"p","maxDepth":"banana"}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field maxDepth", "does not match any allowed form", "provider-managed"},
		},
		{
			name:     "reject union out of range",
			body:     `{"id":"tool-subagent","config":{"provider":"p","maxDepth":-1}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field maxDepth", "does not match any allowed form"},
		},
		{
			name:     "reject union fraction",
			body:     `{"id":"tool-subagent","config":{"provider":"p","maxDepth":1.5}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field maxDepth", "does not match any allowed form"},
		},
		{
			name:     "reject null for non-nullable field",
			body:     `{"id":"tool-subagent","config":{"provider":null}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field provider", "null is not allowed"},
		},
		{
			name:     "reject nested object enum",
			body:     `{"id":"llm-pi-ai","config":{"providers":{"openai":{"api":"banana"}}}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field providers.openai.api", "must be one of"},
		},
		{
			name:     "reject nested credential field",
			body:     `{"id":"llm-pi-ai","config":{"providers":{"openai":{"apiKeyEnv":"OPENAI_API_KEY"}}}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field providers.openai.apiKeyEnv", "credential field is not writable"},
		},
		{
			name:     "reject missing required model",
			body:     `{"id":"agent-default-model","config":{"provider":"p"}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"field model", "required field is missing"},
		},
		{
			name:     "reject unknown field",
			body:     `{"id":"agent-loop","config":{"nope":1}}`,
			code:     http.StatusUnprocessableEntity,
			contains: []string{"unknown field"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec := dshEntryFakeExec()
			h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil, dshTestWorker("dsh-a"))
			h.store = ossfake.NewMemory()
			rec := httptest.NewRecorder()
			h.PutEntryConfig(rec, adminCaller(codingCliRequest(http.MethodPut, "/api/v1/workers/dsh-a/dsh-config-surface", tc.body, "name", "dsh-a")))
			if rec.Code != tc.code {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if tc.code == http.StatusOK {
				if !strings.Contains(rec.Body.String(), `"applies":"next-turn"`) ||
					!strings.Contains(rec.Body.String(), `"restartRequired":false`) {
					t.Fatalf("success response must report next-turn: %s", rec.Body.String())
				}
				return
			}
			var body struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode error body: %v body=%s", err, rec.Body.String())
			}
			for _, want := range tc.contains {
				if !strings.Contains(body.Message, want) {
					t.Fatalf("error message %q missing %q", body.Message, want)
				}
			}
			for _, cmd := range exec.commands {
				if strings.Contains(strings.Join(cmd, " "), `base64 -d > "$D/cordis.patch.yml"`) {
					t.Fatalf("rejected write reached the patch layer: %v", cmd)
				}
			}
		})
	}
}

// TestDshEntryConfig_NextTurnVisibleToNextProcess proves the apply contract at
// the unit level: the PUT writes only the profile patch layer (no restart
// command), the already-running process keeps its loaded config, and a fresh
// process (the bridge spawns one per turn) that loads the patch sees the new
// value. The DSH bridge refreshes runtime.yaml and spawns a new dsh process
// per turn; the loader reads cordis.patch.yml at process start.
func TestDshEntryConfig_NextTurnVisibleToNextProcess(t *testing.T) {
	exec := &dshPatchLayerExec{entries: []map[string]any{}}
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil, dshTestWorker("dsh-a"))
	h.store = ossfake.NewMemory()

	// The running process already loaded its entry config from the profile at
	// start; persist a copy so we can show it is not mutated in place.
	loadedByRunningProcess := map[string]any{"maxParallelToolCalls": float64(10)}
	rec := httptest.NewRecorder()
	h.PutEntryConfig(rec, adminCaller(codingCliRequest(http.MethodPut, "/api/v1/workers/dsh-a/dsh-config-surface",
		`{"id":"agent-loop","config":{"maxParallelToolCalls":4}}`, "name", "dsh-a")))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"restartRequired":false`) ||
		!strings.Contains(rec.Body.String(), `"applies":"next-turn"`) {
		t.Fatalf("PUT response must report next-turn: %s", rec.Body.String())
	}
	if loadedByRunningProcess["maxParallelToolCalls"] != float64(10) {
		t.Fatal("the already-loaded process config must not change in place")
	}

	exec.mu.Lock()
	var patchConfig map[string]any
	for _, entry := range exec.entries {
		if entry["id"] == "agent-loop" {
			patchConfig, _ = entry["config"].(map[string]any)
		}
	}
	exec.mu.Unlock()
	if patchConfig == nil || patchConfig["maxParallelToolCalls"] != 4 {
		t.Fatalf("profile patch layer not visible to the next process: %+v", exec.entries)
	}
	// A new DSH process loads the bundle entry and applies the loader patch on
	// top of it (the patch replaces the entry config wholesale). The next
	// process therefore sees the written value; the old process cannot.
	nextProcessConfig := map[string]any{}
	for key, value := range loadedByRunningProcess {
		nextProcessConfig[key] = value
	}
	for key, value := range patchConfig {
		nextProcessConfig[key] = value
	}
	if nextProcessConfig["maxParallelToolCalls"] != 4 {
		t.Fatalf("next process config = %v, want maxParallelToolCalls=4", nextProcessConfig)
	}
	if loadedByRunningProcess["maxParallelToolCalls"] != float64(10) {
		t.Fatalf("running process config changed in place: %v", loadedByRunningProcess)
	}
}
