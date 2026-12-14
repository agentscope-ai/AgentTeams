package deepseek

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	rc "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"
)

// fakeStore is an in-memory KeyStore.
type fakeStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (f *fakeStore) PutObject(_ context.Context, key string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = append([]byte(nil), data...)
	return nil
}

func (f *fakeStore) GetObject(_ context.Context, key string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.objects[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), d...), nil
}

func (f *fakeStore) Stat(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.objects[key]; !ok {
		return os.ErrNotExist
	}
	return nil
}

// fixtureDocument mirrors the live controller projection for a
// deepseek-harness worker.
const fixtureDocument = `
apiVersion: agentteams.io/v1beta1
kind: MemberRuntimeConfig
metadata:
  generation: 2
  updatedAt: "2026-12-11T14:15:55Z"
member:
  name: dsh-lab-lead
  runtimeName: dsh-lab-lead
  role: team_leader
  runtime: deepseek-harness
  matrixUserId: '@dsh-lab-lead:matrix-local.agentteams.io:20080'
  personalRoomId: '!lINEuAiXpQEvlnhA5y:matrix-local.agentteams.io:20080'
storage:
  memberPrefix: agents/dsh-lab-lead
  sharedPrefix: teams/DSH Lab/shared
  teamPrefix: teams/DSH Lab
  globalSharedPrefix: shared
desired:
  state: Running
  model:
    providerId: agentteams-gateway
    model: qwen3.6-27b-fp8
    gatewayUrl: https://higress.sat.cctechstudio.com:7113
    input:
    - text
credentials:
  gatewayKeyEnv: AGENTTEAMS_WORKER_GATEWAY_KEY
  matrixTokenEnv: AGENTTEAMS_WORKER_MATRIX_TOKEN
`

func newManager(store *fakeStore) *ConfigManager {
	return NewConfigManager(New(), store)
}

func revOfBytes(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func TestValidRev(t *testing.T) {
	if !ValidRev(strings.Repeat("a", 64)) {
		t.Fatal("expected a 64-char hex string to be valid")
	}
	if ValidRev("abc") || ValidRev(strings.ToUpper(strings.Repeat("a", 64))) || ValidRev("") {
		t.Fatal("expected malformed revs to be invalid")
	}
}

func TestRead(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/dsh-lab-lead/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	st, err := m.Read(context.Background(), "dsh-lab-lead")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if st.Runtime != "deepseek-harness" {
		t.Fatalf("runtime = %q", st.Runtime)
	}
	if st.Rev != revOfBytes([]byte(fixtureDocument)) {
		t.Fatalf("rev mismatch: %q", st.Rev)
	}
	if st.Applied != rc.StateApplied {
		t.Fatalf("applied = %q", st.Applied)
	}
	// values are nested: field keys are dotted paths addressing the
	// nested values document (contract shared with the openclaw plane
	// and the workbench's resolvePath).
	model, ok := st.Values["model"].(map[string]any)
	if !ok {
		t.Fatalf("values not nested: %v", st.Values)
	}
	// model.provider is no longer part of the declared surface (the gateway
	// route fixes it), so it is not projected either.
	if _, ok := model["provider"]; ok {
		t.Fatalf("model.provider must not be projected: %v", model)
	}
	if got := model["model"]; got != "qwen3.6-27b-fp8" {
		t.Fatalf("model.model = %v", got)
	}
	if got := model["baseUrl"]; got != "https://higress.sat.cctechstudio.com:7113" {
		t.Fatalf("model.baseUrl = %v", got)
	}
}

func TestReadMissingObject(t *testing.T) {
	m := newManager(&fakeStore{objects: map[string][]byte{}})
	_, err := m.Read(context.Background(), "dsh-lab-lead")
	var missing *rc.ConfigFileMissingError
	if !errors.As(err, &missing) {
		t.Fatalf("expected ConfigFileMissingError, got %v", err)
	}
}

func TestReadIdentityMismatch(t *testing.T) {
	doc := strings.Replace(fixtureDocument, "runtime: deepseek-harness", "runtime: pi", 1)
	m := newManager(&fakeStore{objects: map[string][]byte{"agents/dsh-lab-lead/runtime/runtime.yaml": []byte(doc)}})
	if _, err := m.Read(context.Background(), "dsh-lab-lead"); err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatalf("expected identity error, got %v", err)
	}
}

func TestWriteUnknownField(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/dsh-lab-lead/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	_, err := m.Write(context.Background(), "dsh-lab-lead", map[string]any{"bogus.key": "x"}, "")
	var unknown *rc.UnknownFieldsError
	if !errors.As(err, &unknown) || len(unknown.Fields) != 1 || unknown.Fields[0] != "bogus.key" {
		t.Fatalf("expected UnknownFieldsError{[bogus.key]}, got %v", err)
	}
}

func TestRollbackMissingSnapshot(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/dsh-lab-lead/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	_, err := m.Rollback(context.Background(), "dsh-lab-lead", strings.Repeat("f", 64))
	var verr *rc.ValidationError
	if !errors.As(err, &verr) || !strings.Contains(err.Error(), "no pre-write snapshot") {
		t.Fatalf("expected missing-snapshot rejection, got %v", err)
	}
}

func TestRollbackInvalidRev(t *testing.T) {
	m := newManager(&fakeStore{objects: map[string][]byte{}})
	_, err := m.Rollback(context.Background(), "dsh-lab-lead", "xyz")
	var verr *rc.ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("expected ValidationError, got %v", err)
	}
}

func TestWriteEmptyPatch(t *testing.T) {
	m := newManager(&fakeStore{objects: map[string][]byte{}})
	_, err := m.Write(context.Background(), "dsh-lab-lead", nil, "")
	var verr *rc.ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("expected ValidationError, got %v", err)
	}
}

func TestWriteUndeclaredKeyRejected(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/dsh-lab-lead/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	// runtime.maxTokens is no longer declared: the plane rejects it as an
	// unknown field instead of offering a control the worker never reads.
	_, err := m.Write(context.Background(), "dsh-lab-lead", map[string]any{"runtime.maxTokens": 8192}, "")
	var unknown *rc.UnknownFieldsError
	if !errors.As(err, &unknown) || len(unknown.Fields) != 1 || unknown.Fields[0] != "runtime.maxTokens" {
		t.Fatalf("expected UnknownFieldsError{[runtime.maxTokens]}, got %v", err)
	}
}

func TestWriteMCPServers(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/dsh-lab-lead/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	// The v8 surface declares assigned streamable-HTTP MCP servers: a valid
	// entry is stored under desired.mcpServers, and an entry the image adapter
	// would reject (reserved name) fails at write time.
	if _, err := m.Write(context.Background(), "dsh-lab-lead", map[string]any{
		"mcp": map[string]any{"servers": map[string]any{"mytools": map[string]any{"url": "https://mcp.example:8443/mcp"}}},
	}, ""); err != nil {
		t.Fatalf("valid mcp.servers write failed: %v", err)
	}
	if _, err := m.Write(context.Background(), "dsh-lab-lead", map[string]any{
		"mcp": map[string]any{"servers": map[string]any{"teamharness": map[string]any{"url": "https://mcp.example:8443/mcp"}}},
	}, ""); err == nil {
		t.Fatal("reserved teamharness MCP server must be rejected")
	}
}

func TestWriteProviderRejected(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/dsh-lab-lead/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	_, err := m.Write(context.Background(), "dsh-lab-lead", map[string]any{"model.provider": "some-other-provider"}, "")
	var unknown *rc.UnknownFieldsError
	if !errors.As(err, &unknown) || len(unknown.Fields) != 1 || unknown.Fields[0] != "model.provider" {
		t.Fatalf("expected UnknownFieldsError{[model.provider]}, got %v", err)
	}
}

func TestSurfaceCarriesOnlyGatewayEndpoint(t *testing.T) {
	// v11: the model id binding stays a Worker field; the gateway endpoint,
	// the output-token budget and the wire family are real levers consumed by
	// the worker image, so the surface declares exactly those model.* keys.
	surface := (&Adapter{}).Surface()
	var modelKeys []string
	for _, key := range surface.Keys() {
		if strings.HasPrefix(key, "model.") {
			modelKeys = append(modelKeys, key)
		}
	}
	wantModelKeys := map[string]bool{KeyModelBaseURL: true, KeyModelMaxTokens: true, KeyModelWire: true}
	if len(modelKeys) != len(wantModelKeys) {
		t.Fatalf("model.* surface keys = %v; want %v", modelKeys, wantModelKeys)
	}
	for _, key := range modelKeys {
		if !wantModelKeys[key] {
			t.Fatalf("unexpected model.* surface key %q (keys=%v)", key, modelKeys)
		}
	}
	for _, want := range []string{KeyPromptIdentity, KeyPromptSoul, KeyPromptAgents} {
		if _, ok := surface.Field(want); !ok {
			t.Fatalf("surface is missing the prompt field %q (keys=%v)", want, surface.Keys())
		}
	}
}

func TestWritePromptOverlay(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/dsh-lab-lead/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	res, err := m.Write(context.Background(), "dsh-lab-lead", map[string]any{KeyPromptIdentity: "identity text"}, "")
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if len(res.PendingRestart) != 0 {
		t.Fatalf("pendingRestart=%v, want empty: prompt is next-turn", res.PendingRestart)
	}
	st, err := m.Read(context.Background(), "dsh-lab-lead")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	prompt, _ := st.Values["prompt"].(map[string]any)
	if prompt["identity"] != "identity text" {
		t.Fatalf("values.prompt=%v, want the written identity", st.Values["prompt"])
	}
}

func TestSurfaceFieldsApplyNextTurn(t *testing.T) {
	surface := (&Adapter{}).Surface()
	for _, key := range []string{
		KeyModelBaseURL,
		KeyPromptIdentity, KeyPromptSoul, KeyPromptAgents,
		KeyMCPServers, KeySkills,
	} {
		field, ok := surface.Field(key)
		if !ok {
			t.Fatalf("surface is missing %s", key)
		}
		if field.Applies != rc.AppliesNextTurn {
			t.Fatalf("%s applies=%q, want %q", key, field.Applies, rc.AppliesNextTurn)
		}
	}
}

func TestPendingRestartKeysOnlyRestartFields(t *testing.T) {
	surface := rc.Surface{Faces: []rc.Face{{ID: "x", Fields: []rc.Field{
		{Key: "hot", Applies: rc.AppliesHot},
		{Key: "next", Applies: rc.AppliesNextTurn},
		{Key: "restart", Applies: rc.AppliesRestart},
	}}}}
	got := pendingRestartKeys(surface, []string{"hot", "next", "restart", "unknown"})
	if len(got) != 1 || got[0] != "restart" {
		t.Fatalf("pendingRestartKeys=%v, want [restart]", got)
	}
}

func TestWriteModelRejectedAsRuntimeConfig(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/dsh-lab-lead/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	// The model is the Worker model field, not runtime config.
	_, err := m.Write(context.Background(), "dsh-lab-lead", map[string]any{"model.model": "x"}, "")
	var unknown *rc.UnknownFieldsError
	if !errors.As(err, &unknown) || len(unknown.Fields) != 1 || unknown.Fields[0] != "model.model" {
		t.Fatalf("expected UnknownFieldsError{[model.model]}, got %v", err)
	}
}

func TestApplyMCPServers(t *testing.T) {
	doc := map[string]any{}
	value := map[string]any{"probe": map[string]any{"url": "http://127.0.0.1:9001/mcp"}}
	if ok, reason, err := applyKey(doc, KeyMCPServers, value); err != nil || !ok || reason != "" {
		t.Fatalf("applyKey mcp.servers = %v %q %v", ok, reason, err)
	}
	desired, _ := doc["desired"].(map[string]any)
	servers, _ := desired["mcpServers"].([]any)
	if len(servers) != 1 {
		t.Fatalf("desired.mcpServers = %v; want one entry", servers)
	}
	entry, _ := servers[0].(map[string]any)
	if entry["name"] != "probe" || entry["url"] != "http://127.0.0.1:9001/mcp" {
		t.Fatalf("mcp entry = %v", entry)
	}
	bad := map[string]any{
		"teamharness": map[string]any{"url": "http://127.0.0.1:9001/mcp"},
		"no-scheme":   map[string]any{"url": "127.0.0.1:9001/mcp"},
		"creds":       map[string]any{"url": "http://user:pass@127.0.0.1/mcp"},
		"unknown":     map[string]any{"url": "http://127.0.0.1/mcp", "command": "x"},
		"empty-url":   map[string]any{},
	}
	for name, value := range bad {
		if _, _, err := applyKey(map[string]any{}, KeyMCPServers, map[string]any{name: value}); err == nil {
			t.Fatalf("mcp entry %q should be rejected", name)
		}
	}
}

func TestProjectMCPServers(t *testing.T) {
	doc := map[string]any{"desired": map[string]any{"mcpServers": []any{
		map[string]any{"name": "probe", "url": "http://127.0.0.1:9001/mcp"},
	}}}
	values := projectValues(doc)
	mcp, _ := values["mcp"].(map[string]any)
	servers, _ := mcp["servers"].(map[string]any)
	entry, _ := servers["probe"].(map[string]any)
	if entry["url"] != "http://127.0.0.1:9001/mcp" {
		t.Fatalf("projected mcp = %v", values)
	}
}

func TestApplySkills(t *testing.T) {
	doc := map[string]any{}
	if ok, reason, err := applyKey(doc, KeySkills, []any{"alpha", "beta.skill-1"}); err != nil || !ok || reason != "" {
		t.Fatalf("applyKey skills = %v %q %v", ok, reason, err)
	}
	desired, _ := doc["desired"].(map[string]any)
	names, _ := desired["skills"].([]any)
	if len(names) != 2 || names[0] != "alpha" || names[1] != "beta.skill-1" {
		t.Fatalf("desired.skills = %v", names)
	}
	if _, _, err := applyKey(map[string]any{}, KeySkills, []any{"../escape"}); err == nil {
		t.Fatal("path-like skill name must be rejected")
	}
	if _, _, err := applyKey(map[string]any{}, KeySkills, []any{"alpha", "alpha"}); err == nil {
		t.Fatal("duplicate skill name must be rejected")
	}
	if _, _, err := applyKey(map[string]any{}, KeySkills, "alpha"); err == nil {
		t.Fatal("non-list skills value must be rejected")
	}
}

func TestProjectSkills(t *testing.T) {
	doc := map[string]any{"desired": map[string]any{"skills": []any{"alpha", "beta"}}}
	values := projectValues(doc)
	names, _ := values["skills"].([]any)
	if len(names) != 2 || names[0] != "alpha" {
		t.Fatalf("projected skills = %v", values)
	}
}

func TestWriteBaseURLValidationAndClear(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/dsh-lab-lead/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	for _, value := range []string{"https://evil.example/v1", "https://user:pass@higress.sat.cctechstudio.com:7113", "ftp://higress.sat.cctechstudio.com:7113"} {
		_, err := m.Write(context.Background(), "dsh-lab-lead", map[string]any{"model.baseUrl": value}, "")
		var verr *rc.ValidationError
		if !errors.As(err, &verr) {
			t.Fatalf("expected ValidationError for %q, got %v", value, err)
		}
	}
	if _, err := m.Write(context.Background(), "dsh-lab-lead", map[string]any{"model.baseUrl": "https://higress.sat.cctechstudio.com:7113/v1"}, ""); err != nil {
		t.Fatalf("same-origin override rejected: %v", err)
	}
	if _, err := m.Write(context.Background(), "dsh-lab-lead", map[string]any{"model.baseUrl": ""}, ""); err != nil {
		t.Fatalf("clear model.baseUrl: %v", err)
	}
	st, err := m.Read(context.Background(), "dsh-lab-lead")
	if err != nil {
		t.Fatal(err)
	}
	if _, present := st.Values["model"].(map[string]any)["baseUrl"]; present {
		t.Fatalf("cleared baseUrl still projected: %#v", st.Values["model"])
	}
}

func TestWriteBaseURLFailsClosedOnMalformedCurrent(t *testing.T) {
	doc := strings.Replace(fixtureDocument,
		"    gatewayUrl: https://higress.sat.cctechstudio.com:7113\n",
		"    gatewayUrl: \"://bad\"\n", 1)
	store := &fakeStore{objects: map[string][]byte{"agents/dsh-lab-lead/runtime/runtime.yaml": []byte(doc)}}
	m := newManager(store)
	for _, value := range []string{
		"https://higress.sat.cctechstudio.com:7113/v1", // same origin, still rejected
		"https://evil.example/v1",
	} {
		_, err := m.Write(context.Background(), "dsh-lab-lead", map[string]any{"model.baseUrl": value}, "")
		var verr *rc.ValidationError
		if !errors.As(err, &verr) {
			t.Fatalf("expected ValidationError for %q with malformed current gateway, got %v", value, err)
		}
		if !strings.Contains(err.Error(), "stored gateway URL is malformed") {
			t.Fatalf("unexpected error %v", err)
		}
	}
}
