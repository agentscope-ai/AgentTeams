// Package server — tests for the DSH dynamic entry-config surface.
package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"gopkg.in/yaml.v3"
)

// dshEntryTestSchema is a trimmed dump-config-schema document: three
// schemaful entries (plugin-manager is protected, agent-loop carries the
// nullable/enum fields, session-title is schemaful), one absent entry, plus a
// credential field and null-only/untyped fields to exercise filtering.
const dshEntryTestSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$defs": {
    "config70": {"anyOf": [
      {"type": ["object", "null"], "properties": {
        "maxParallelToolCalls": {"anyOf": [{"minimum": 1, "type": ["integer", "null"]}, {"$ref": "#/$defs/loaderExpression"}], "default": 10},
        "approvalPolicy": {"anyOf": [{"anyOf": [{"anyOf": [{"const": "ask", "not": {"type": "null"}}, {"const": "never", "not": {"type": "null"}}]}, {"type": "null"}]}, {"$ref": "#/$defs/loaderExpression"}], "default": "ask"},
        "thinking": {"anyOf": [{"enum": ["enabled", "disabled"]}, {"type": "null"}], "default": "enabled"},
        "agents": {"anyOf": [{"type": "null"}, {"$ref": "#/$defs/loaderExpression"}], "description": "Removed."}
      }},
      {"$ref": "#/$defs/loaderExpression"}
    ], "default": {}},
    "config5": {"anyOf": [
      {"type": ["object", "null"], "properties": {"maxTitleBytes": {"type": "integer", "default": 80}}},
      {"$ref": "#/$defs/loaderExpression"}
    ]},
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
		`"entry_count":4`, `"schemaful_count":3`, `"agent-loop"`, `"session-title"`, `"writable":true`,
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
	if !strings.Contains(rec.Body.String(), `"restartRequired":true`) {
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
