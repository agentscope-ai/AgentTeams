package pi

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
// pi worker.
const fixtureDocument = `
apiVersion: agentteams.io/v1beta1
kind: MemberRuntimeConfig
metadata:
  generation: 2
  updatedAt: "2026-12-11T14:15:55Z"
member:
  name: pi-lab-w1
  runtimeName: pi-lab-w1
  role: worker
  runtime: pi
  matrixUserId: '@pi-lab-w1:matrix-local.agentteams.io:20080'
  personalRoomId: '!lINEuAiXpQEvlnhA5y:matrix-local.agentteams.io:20080'
storage:
  memberPrefix: agents/pi-lab-w1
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
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	st, err := m.Read(context.Background(), "pi-lab-w1")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if st.Runtime != "pi" {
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
	// model.provider is no longer declared (the gateway route fixes it).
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
	_, err := m.Read(context.Background(), "pi-lab-w1")
	var missing *rc.ConfigFileMissingError
	if !errors.As(err, &missing) {
		t.Fatalf("expected ConfigFileMissingError, got %v", err)
	}
}

func TestReadIdentityMismatch(t *testing.T) {
	doc := strings.Replace(fixtureDocument, "runtime: pi", "runtime: deepseek-harness", 1)
	m := newManager(&fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(doc)}})
	if _, err := m.Read(context.Background(), "pi-lab-w1"); err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatalf("expected identity error, got %v", err)
	}
}

func TestWriteUnknownField(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	_, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{"bogus.key": "x"}, "")
	var unknown *rc.UnknownFieldsError
	if !errors.As(err, &unknown) || len(unknown.Fields) != 1 || unknown.Fields[0] != "bogus.key" {
		t.Fatalf("expected UnknownFieldsError{[bogus.key]}, got %v", err)
	}
}

func TestRollbackMissingSnapshot(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	_, err := m.Rollback(context.Background(), "pi-lab-w1", strings.Repeat("f", 64))
	var verr *rc.ValidationError
	if !errors.As(err, &verr) || !strings.Contains(err.Error(), "no pre-write snapshot") {
		t.Fatalf("expected missing-snapshot rejection, got %v", err)
	}
}

func TestRollbackInvalidRev(t *testing.T) {
	m := newManager(&fakeStore{objects: map[string][]byte{}})
	_, err := m.Rollback(context.Background(), "pi-lab-w1", "xyz")
	var verr *rc.ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("expected ValidationError, got %v", err)
	}
}

func TestWriteEmptyPatch(t *testing.T) {
	m := newManager(&fakeStore{objects: map[string][]byte{}})
	_, err := m.Write(context.Background(), "pi-lab-w1", nil, "")
	var verr *rc.ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("expected ValidationError, got %v", err)
	}
}

func TestWriteUndeclaredKeyRejected(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	// runtime.maxSteps is no longer declared: the plane rejects it as an
	// unknown field instead of offering a control the worker never reads.
	_, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{"runtime.maxSteps": 8}, "")
	var unknown *rc.UnknownFieldsError
	if !errors.As(err, &unknown) || len(unknown.Fields) != 1 || unknown.Fields[0] != "runtime.maxSteps" {
		t.Fatalf("expected UnknownFieldsError{[runtime.maxSteps]}, got %v", err)
	}
}

func TestWriteMCPServersAccepted(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	_, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{
		"mcp": map[string]any{"servers": map[string]any{
			"mytools": map[string]any{"url": "https://mcp.example:8443", "transport": "streamable-http"},
		}},
	}, "")
	if err != nil {
		t.Fatalf("Write mcp.servers: %v", err)
	}
	st, err := m.Read(context.Background(), "pi-lab-w1")
	if err != nil {
		t.Fatal(err)
	}
	servers, ok := st.Values["mcp"].(map[string]any)["servers"].(map[string]any)
	if !ok {
		t.Fatalf("values.mcp.servers = %#v", st.Values["mcp"])
	}
	entry, ok := servers["mytools"].(map[string]any)
	if !ok || entry["url"] != "https://mcp.example:8443" || entry["transport"] != "streamable-http" {
		t.Fatalf("projected MCP server = %#v", servers)
	}
}

func TestWriteMCPServerNameRejected(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	_, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{
		"mcp": map[string]any{"servers": map[string]any{"bad.name": map[string]any{"url": "https://mcp.example:8443"}}},
	}, "")
	var verr *rc.ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("expected ValidationError for invalid Pi MCP server name, got %v", err)
	}
}

func TestWriteProviderRejected(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	_, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{"model.provider": "other"}, "")
	var unknown *rc.UnknownFieldsError
	if !errors.As(err, &unknown) || len(unknown.Fields) != 1 || unknown.Fields[0] != "model.provider" {
		t.Fatalf("expected UnknownFieldsError{[model.provider]}, got %v", err)
	}
}

func TestSurfaceDeclaresRuntimeConfig(t *testing.T) {
	// v9: Pi-native settings/mcp/model capabilities plus the v7 gateway.
	// Runtime limits are read at container start; the rest are next-turn via
	// the bridge renderer + idle process recycle.
	surface := (&Adapter{}).Surface()
	if surface.SurfaceVersion != "2026-12-15-v10" {
		t.Fatalf("surfaceVersion = %q", surface.SurfaceVersion)
	}
	want := []string{
		KeyModelBaseURL,
		KeyModelWire,
		KeyModelMaxTokens,
		KeyModelContextWindow,
		KeyModelReasoning,
		KeySettingsDefaultTools,
		KeySettingsDefaultThinkingLevel,
		KeySettingsCompactionEnabled,
		KeySettingsCompactionReserveTokens,
		KeySettingsCompactionKeepRecentTokens,
		KeySettingsRetryEnabled,
		KeySettingsRetryMaxRetries,
		KeySettingsRetryBaseDelayMs,
		KeySettingsRetryMaxAgentDelayMs,
		KeySettingsRetryProviderMaxRetryDelayMs,
		KeySettingsBranchSummaryReserveTokens,
		KeySettingsBranchSummarySkipPrompt,
		KeySettingsCodemodeMode,
		KeySettingsCodemodeInlineBudget,
		KeySettingsEnableSkillCommands,
		KeySettingsSteeringMode,
		KeySettingsFollowUpMode,
		KeyMCPServers,
		KeyRuntimeMaxRoomProcesses,
		KeyRuntimeIdleReapMinutes,
		KeyRuntimeTurnTimeoutSeconds,
		KeyRuntimeMirrorIntervalSeconds,
		KeyRuntimePackageOpTimeoutSeconds,
	}
	keys := surface.Keys()
	if len(keys) != len(want) {
		t.Fatalf("surface declares %v; want %v", keys, want)
	}
	for _, key := range want {
		field, ok := surface.Field(key)
		if !ok {
			t.Fatalf("surface is missing %s (keys=%v)", key, keys)
		}
		wantApply := rc.AppliesNextTurn
		if strings.HasPrefix(key, "runtime.") {
			wantApply = rc.AppliesRestart
		}
		if field.Applies != wantApply {
			t.Fatalf("%s applies = %q; want %q", key, field.Applies, wantApply)
		}
	}
}

func TestWritePISettingsAndCapabilities(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	_, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{
		"settings": map[string]any{
			"defaultTools":         []any{"read", "+codemode"},
			"defaultThinkingLevel": "high",
			"compaction":           map[string]any{"enabled": false, "reserveTokens": 8192, "keepRecentTokens": 12000},
			"retry":                map[string]any{"enabled": true, "maxRetries": 5, "baseDelayMs": 1500},
		},
		"model": map[string]any{
			"maxTokens":     4096,
			"contextWindow": 200000,
			"reasoning":     true,
		},
		"runtime": map[string]any{"packageOpTimeoutSeconds": 900},
	}, "")
	if err != nil {
		t.Fatalf("Write v8 surface: %v", err)
	}
	st, err := m.Read(context.Background(), "pi-lab-w1")
	if err != nil {
		t.Fatal(err)
	}
	settings := st.Values["settings"].(map[string]any)
	if got := settings["defaultThinkingLevel"]; got != "high" {
		t.Fatalf("settings.defaultThinkingLevel = %v", got)
	}
	tools := settings["defaultTools"].([]any)
	if len(tools) != 2 || tools[1] != "+codemode" {
		t.Fatalf("settings.defaultTools = %#v", tools)
	}
	compaction := settings["compaction"].(map[string]any)
	if compaction["enabled"] != false || compaction["reserveTokens"] != 8192 || compaction["keepRecentTokens"] != 12000 {
		t.Fatalf("settings.compaction = %#v", compaction)
	}
	retry := settings["retry"].(map[string]any)
	if retry["enabled"] != true || retry["maxRetries"] != 5 || retry["baseDelayMs"] != 1500 {
		t.Fatalf("settings.retry = %#v", retry)
	}
	model := st.Values["model"].(map[string]any)
	if model["maxTokens"] != 4096 || model["contextWindow"] != 200000 || model["reasoning"] != true {
		t.Fatalf("model capabilities = %#v", model)
	}
	runtime := st.Values["runtime"].(map[string]any)
	if runtime["packageOpTimeoutSeconds"] != 900 {
		t.Fatalf("runtime.packageOpTimeoutSeconds = %v", runtime["packageOpTimeoutSeconds"])
	}

	// A nil value clears one managed setting; explicit false/zero remain
	// distinguishable in the stored document.
	if _, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{
		"settings.compaction.enabled": nil,
		"settings.retry.maxRetries":   0,
	}, ""); err != nil {
		t.Fatalf("clear compaction.enabled: %v", err)
	}
	st, err = m.Read(context.Background(), "pi-lab-w1")
	if err != nil {
		t.Fatal(err)
	}
	compaction = st.Values["settings"].(map[string]any)["compaction"].(map[string]any)
	if _, present := compaction["enabled"]; present {
		t.Fatalf("cleared compaction.enabled still projected: %#v", compaction)
	}
	retry = st.Values["settings"].(map[string]any)["retry"].(map[string]any)
	if retry["maxRetries"] != 0 {
		t.Fatalf("explicit retry.maxRetries=0 lost: %#v", retry)
	}
}

func TestWriteSettingsValidation(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	for name, patch := range map[string]map[string]any{
		"bad thinking level":  {"settings.defaultThinkingLevel": "turbo"},
		"empty tool name":     {"settings.defaultTools": []any{"read", " "}},
		"bad max retries":     {"settings.retry.maxRetries": 101},
		"bad package timeout": {"runtime.packageOpTimeoutSeconds": 30},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := m.Write(context.Background(), "pi-lab-w1", patch, "")
			var verr *rc.ValidationError
			if !errors.As(err, &verr) {
				t.Fatalf("expected ValidationError, got %v", err)
			}
		})
	}
}

func TestContextWindowSurfaceFallsBackToCatalog(t *testing.T) {
	doc := strings.Replace(fixtureDocument, "    gatewayUrl: https://higress.sat.cctechstudio.com:7113\n",
		"    gatewayUrl: https://higress.sat.cctechstudio.com:7113\n    catalogContextWindow: 150000\n", 1)
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(doc)}}
	m := newManager(store)
	st, err := m.Read(context.Background(), "pi-lab-w1")
	if err != nil {
		t.Fatal(err)
	}
	model := st.Values["model"].(map[string]any)
	if model["contextWindow"] != 150000 {
		t.Fatalf("catalog contextWindow not projected: %#v", model)
	}
	// An explicit override wins and clearing it returns to the catalog value.
	if _, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{"model.contextWindow": 200000}, ""); err != nil {
		t.Fatal(err)
	}
	st, _ = m.Read(context.Background(), "pi-lab-w1")
	if got := st.Values["model"].(map[string]any)["contextWindow"]; got != 200000 {
		t.Fatalf("override contextWindow = %v", got)
	}
	if _, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{"model.contextWindow": 0}, ""); err != nil {
		t.Fatal(err)
	}
	st, _ = m.Read(context.Background(), "pi-lab-w1")
	if got := st.Values["model"].(map[string]any)["contextWindow"]; got != 150000 {
		t.Fatalf("cleared contextWindow = %v, want catalog 150000", got)
	}
}

func TestWriteBaseURLValidationAndClear(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)

	for name, value := range map[string]string{
		"not a url":         "://bad",
		"wrong scheme":      "ftp://higress.sat.cctechstudio.com:7113",
		"embedded userinfo": "https://user:pass@higress.sat.cctechstudio.com:7113",
		"query string":      "https://higress.sat.cctechstudio.com:7113/v1?x=1",
		"other host":        "https://evil.example/v1",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{"model.baseUrl": value}, "")
			var verr *rc.ValidationError
			if !errors.As(err, &verr) {
				t.Fatalf("expected ValidationError for %q, got %v", value, err)
			}
		})
	}
	// Same origin, different path is the escape hatch that remains available.
	if _, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{"model.baseUrl": "https://higress.sat.cctechstudio.com:7113/v1"}, ""); err != nil {
		t.Fatalf("same-origin override rejected: %v", err)
	}
	st, _ := m.Read(context.Background(), "pi-lab-w1")
	if got := st.Values["model"].(map[string]any)["baseUrl"]; got != "https://higress.sat.cctechstudio.com:7113/v1" {
		t.Fatalf("baseUrl = %v", got)
	}
	// Empty string clears the override.
	if _, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{"model.baseUrl": ""}, ""); err != nil {
		t.Fatalf("clear model.baseUrl: %v", err)
	}
	st, _ = m.Read(context.Background(), "pi-lab-w1")
	if _, present := st.Values["model"].(map[string]any)["baseUrl"]; present {
		t.Fatalf("cleared baseUrl still projected: %#v", st.Values["model"])
	}
}

func TestWriteBaseURLFailsClosedOnMalformedCurrent(t *testing.T) {
	doc := strings.Replace(fixtureDocument,
		"    gatewayUrl: https://higress.sat.cctechstudio.com:7113\n",
		"    gatewayUrl: \"://bad\"\n", 1)
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(doc)}}
	m := newManager(store)
	for _, value := range []string{
		"https://higress.sat.cctechstudio.com:7113/v1", // same origin, still rejected
		"https://evil.example/v1",
	} {
		_, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{"model.baseUrl": value}, "")
		var verr *rc.ValidationError
		if !errors.As(err, &verr) {
			t.Fatalf("expected ValidationError for %q with malformed current gateway, got %v", value, err)
		}
		if !strings.Contains(err.Error(), "stored gateway URL is malformed") {
			t.Fatalf("unexpected error %v", err)
		}
	}
}

func TestApplyRuntimeLimits(t *testing.T) {
	doc := map[string]any{}
	if ok, reason, err := applyKey(doc, KeyRuntimeMaxRoomProcesses, float64(8)); err != nil || !ok || reason != "" {
		t.Fatalf("applyKey maxRoomProcesses = %v %q %v", ok, reason, err)
	}
	pi, _ := doc["desired"].(map[string]any)["pi"].(map[string]any)
	if pi["maxRoomProcesses"] != 8 {
		t.Fatalf("maxRoomProcesses = %v; want 8", pi["maxRoomProcesses"])
	}
	if _, _, err := applyKey(doc, KeyRuntimeTurnTimeoutSeconds, 30); err == nil {
		t.Fatal("turnTimeoutSeconds below the minimum must be rejected")
	}
	if _, _, err := applyKey(doc, KeyRuntimeMirrorIntervalSeconds, "30"); err == nil {
		t.Fatal("non-integer mirrorIntervalSeconds must be rejected")
	}
	if _, _, err := applyKey(doc, KeyRuntimePackageOpTimeoutSeconds, 30); err == nil {
		t.Fatal("packageOpTimeoutSeconds below the minimum must be rejected")
	}
}

func TestWriteModelRejectedAsRuntimeConfig(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	// The model is the Worker model field, not runtime config.
	_, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{"model.model": "x"}, "")
	var unknown *rc.UnknownFieldsError
	if !errors.As(err, &unknown) || len(unknown.Fields) != 1 || unknown.Fields[0] != "model.model" {
		t.Fatalf("expected UnknownFieldsError{[model.model]}, got %v", err)
	}
}
