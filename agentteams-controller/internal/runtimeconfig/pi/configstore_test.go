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

func TestWriteMCPServersRejected(t *testing.T) {
	store := &fakeStore{objects: map[string][]byte{"agents/pi-lab-w1/runtime/runtime.yaml": []byte(fixtureDocument)}}
	m := newManager(store)
	// The Pi bridge launches a constant --no-approve RPC process and never
	// reads desired.mcpServers, so mcp.servers is not declared for this runtime.
	_, err := m.Write(context.Background(), "pi-lab-w1", map[string]any{
		"mcp": map[string]any{"servers": map[string]any{"mytools": map[string]any{"url": "https://mcp.example:8443"}}},
	}, "")
	var unknown *rc.UnknownFieldsError
	if !errors.As(err, &unknown) || len(unknown.Fields) == 0 || !strings.HasPrefix(unknown.Fields[0], "mcp.servers") {
		t.Fatalf("expected UnknownFieldsError on mcp.servers, got %v", err)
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
	// v6: the model id stays a Worker field; the gateway endpoint and the four
	// runtime limits are runtime.yaml levers consumed by the image at start.
	surface := (&Adapter{}).Surface()
	want := []string{
		KeyModelBaseURL,
		KeyRuntimeMaxRoomProcesses,
		KeyRuntimeIdleReapMinutes,
		KeyRuntimeTurnTimeoutSeconds,
		KeyRuntimeMirrorIntervalSeconds,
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
		if field.Applies != rc.AppliesRestart {
			t.Fatalf("%s applies = %q; want restart", key, field.Applies)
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
