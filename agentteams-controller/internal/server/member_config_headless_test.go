package server

// The headless runtimes (deepseek-harness, pi) co-own the runtime.yaml
// projection with the member/team reconcilers. A config-surface write must be
// mirrored onto the Worker resource (model -> spec.model, baseUrl -> the
// model-gateway-url annotation) or the next reconcile re-renders the
// projection from the pre-write spec and silently drops the edit. The write
// also persists the applies=restart keys so the config GET keeps reporting
// them until the restart endpoint clears the marker.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig/deepseek"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig/pi"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const headlessRuntimeYAML = `apiVersion: agentteams.io/v1beta1
kind: MemberRuntimeConfig
metadata:
  generation: 1
member:
  name: pi-lab-w1
  runtimeName: pi-lab-w1
  runtime: pi
  role: worker
storage:
  memberPrefix: agents/pi-lab-w1
desired:
  model:
    providerId: agentteams-gateway
    model: qwen3.6-27b-fp8
    gatewayUrl: https://gateway.example:7113
    input:
    - text
`

func newHeadlessConfigRig(t *testing.T) (*MemberConfigHandler, *ossfake.Memory) {
	t.Helper()
	store := ossfake.NewMemory()
	if err := store.PutObject(context.Background(), "agents/pi-lab-w1/runtime/runtime.yaml", []byte(headlessRuntimeYAML)); err != nil {
		t.Fatal(err)
	}
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "pi-lab-w1", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Runtime: "pi", Model: "qwen3.6-27b-fp8"},
	}
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithRuntimeObjects(worker).Build()
	reg := runtimeconfig.NewRegistry()
	reg.Register(pi.New())
	h := NewMemberConfigHandler(k8s, "default", "embedded", nil, nil, store, reg, "openclaw")
	h.execBackend = func(context.Context, string) (runtimeconfig.ExecBackend, error) { return newMemberExec(), nil }
	return h, store
}

func memberConfigRev(t *testing.T, h *MemberConfigHandler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.getConfig(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/members/pi-lab-w1/config", "", "name", "pi-lab-w1")))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET config status=%d body=%s", rec.Code, rec.Body.String())
	}
	var st runtimeconfig.ConfigState
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	return st.Rev
}

const dshTurnTimeoutYAML = `apiVersion: agentteams.io/v1beta1
kind: MemberRuntimeConfig
metadata:
  generation: 1
member:
  name: dsh-lab-lead
  runtimeName: dsh-lab-lead
  runtime: deepseek-harness
  role: worker
storage:
  memberPrefix: agents/dsh-lab-lead
desired:
  runtime:
    turnTimeoutSeconds: 900
`

// TestMirrorDSHTurnTimeoutEnv pins the v10 mirror: the bridge reads
// AGENTTEAMS_DSH_TASK_TIMEOUT_SECONDS from the Worker env, so a configured
// runtime.turnTimeoutSeconds must land there durably (and default to 1800s for
// documents written before the field existed).
func TestMirrorDSHTurnTimeoutEnv(t *testing.T) {
	store := ossfake.NewMemory()
	if err := store.PutObject(context.Background(), "agents/dsh-lab-lead/runtime/runtime.yaml", []byte(dshTurnTimeoutYAML)); err != nil {
		t.Fatal(err)
	}
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "dsh-lab-lead", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Runtime: "deepseek-harness"},
	}
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithRuntimeObjects(worker).Build()
	adapter := deepseek.New()
	reg := runtimeconfig.NewRegistry()
	reg.Register(adapter)
	mgr := deepseek.NewConfigManager(adapter, store)
	h := NewMemberConfigHandler(k8s, "default", "embedded", nil, nil, store, reg, "openclaw")

	live := &v1beta1.Worker{}
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "dsh-lab-lead"}, live); err != nil {
		t.Fatal(err)
	}
	if err := h.mirrorHeadlessRuntimeConfig(context.Background(), live, backend.RuntimeDeepSeekHarness, mgr, nil, map[string]any{}); err != nil {
		t.Fatalf("mirror: %v", err)
	}
	got := &v1beta1.Worker{}
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "dsh-lab-lead"}, got); err != nil {
		t.Fatal(err)
	}
	if env := got.Spec.Env["AGENTTEAMS_DSH_TASK_TIMEOUT_SECONDS"]; env != "900" {
		t.Fatalf("timeout env = %q, want 900", env)
	}
	// A document without the field must fall back to the 1800s default.
	plain := strings.Replace(dshTurnTimeoutYAML, "  runtime:\n    turnTimeoutSeconds: 900\n", "", 1)
	if err := store.PutObject(context.Background(), "agents/dsh-lab-lead/runtime/runtime.yaml", []byte(plain)); err != nil {
		t.Fatal(err)
	}
	got.Spec.Env = nil
	if err := h.mirrorHeadlessRuntimeConfig(context.Background(), got, backend.RuntimeDeepSeekHarness, mgr, nil, map[string]any{}); err != nil {
		t.Fatalf("mirror default: %v", err)
	}
	if env := got.Spec.Env["AGENTTEAMS_DSH_TASK_TIMEOUT_SECONDS"]; env != "1800" {
		t.Fatalf("default timeout env = %q, want 1800", env)
	}
}

// piMirrorRig builds the headless Pi handler plus its write-plane manager with
// either the fixture document or a caller-supplied document.
func piMirrorRig(t *testing.T, document string) (*MemberConfigHandler, *v1beta1.Worker, *pi.ConfigManager, *runtimeconfig.Registry) {
	t.Helper()
	store := ossfake.NewMemory()
	if err := store.PutObject(context.Background(), "agents/pi-lab-w1/runtime/runtime.yaml", []byte(document)); err != nil {
		t.Fatal(err)
	}
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "pi-lab-w1", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Runtime: "pi", Model: "qwen3.6-27b-fp8"},
	}
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithRuntimeObjects(worker).Build()
	reg := runtimeconfig.NewRegistry()
	adapter := pi.New()
	reg.Register(adapter)
	h := NewMemberConfigHandler(k8s, "default", "embedded", nil, nil, store, reg, "openclaw")
	mgr := pi.NewConfigManager(adapter, store)
	live := &v1beta1.Worker{}
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "pi-lab-w1"}, live); err != nil {
		t.Fatal(err)
	}
	return h, live, mgr, reg
}

// TestMirrorPiUnrelatedWriteDoesNotPinGateway guards the B1 correctness fix:
// writing any runtime-native key must not copy the current gateway URL into
// the agentteams.io/model-gateway-url annotation, which would shadow later
// provider changes from the unified model selector.
func TestMirrorPiUnrelatedWriteDoesNotPinGateway(t *testing.T) {
	h, worker, mgr, _ := piMirrorRig(t, headlessRuntimeYAML)
	if err := h.mirrorHeadlessRuntimeConfig(context.Background(), worker, backend.RuntimePI, mgr, []string{"settings.defaultTools"},
		map[string]any{"settings": map[string]any{"defaultTools": []any{"read"}}}); err != nil {
		t.Fatalf("mirror: %v", err)
	}
	if got := worker.GetAnnotations()[v1beta1.AnnotationModelGatewayURL]; got != "" {
		t.Fatalf("unrelated runtime-config write pinned gateway annotation: %q", got)
	}
	// An explicit baseUrl write still creates the override; an empty value
	// clears it again so provider routing is effective.
	if err := h.mirrorHeadlessRuntimeConfig(context.Background(), worker, backend.RuntimePI, mgr, []string{"model.baseUrl"},
		map[string]any{"model.baseUrl": "https://gateway.example:7113/v1"}); err != nil {
		t.Fatalf("mirror explicit baseUrl: %v", err)
	}
	if got := worker.GetAnnotations()[v1beta1.AnnotationModelGatewayURL]; got != "https://gateway.example:7113/v1" {
		t.Fatalf("explicit baseUrl annotation = %q", got)
	}
	if err := h.mirrorHeadlessRuntimeConfig(context.Background(), worker, backend.RuntimePI, mgr, []string{"model.baseUrl"},
		map[string]any{"model.baseUrl": ""}); err != nil {
		t.Fatalf("mirror clear baseUrl: %v", err)
	}
	if _, present := worker.GetAnnotations()[v1beta1.AnnotationModelGatewayURL]; present {
		t.Fatalf("cleared baseUrl left annotation: %q", worker.GetAnnotations()[v1beta1.AnnotationModelGatewayURL])
	}
}

// TestMirrorPiMCPToWorkerSpec pins the v8 mirror: Pi now consumes
// desired.mcpServers, and the reconcile renders that projection from the
// Worker spec, so mcp.servers must be mirrored there durably.
func TestMirrorPiMCPToWorkerSpec(t *testing.T) {
	h, worker, mgr, _ := piMirrorRig(t, headlessRuntimeYAML)
	err := h.mirrorHeadlessRuntimeConfig(context.Background(), worker, backend.RuntimePI, mgr, []string{"mcp.servers"},
		map[string]any{"mcp": map[string]any{"servers": map[string]any{
			"docs": map[string]any{"url": "https://mcp.example:8443", "transport": "streamable-http"},
		}}})
	if err != nil {
		t.Fatalf("mirror: %v", err)
	}
	if len(worker.Spec.McpServers) != 1 || worker.Spec.McpServers[0].Name != "docs" ||
		worker.Spec.McpServers[0].URL != "https://mcp.example:8443" || worker.Spec.McpServers[0].Transport != "streamable-http" {
		t.Fatalf("pi spec mcpServers = %#v", worker.Spec.McpServers)
	}
}

// TestMirrorPiModelCapabilityEnv pins the durable carriers for model.wire and
// model.maxTokens plus the v8 package operation timeout.
func TestMirrorPiModelCapabilityEnv(t *testing.T) {
	document := strings.Replace(headlessRuntimeYAML,
		"    gatewayUrl: https://gateway.example:7113\n",
		"    gatewayUrl: https://gateway.example:7113\n    wire: openai-responses\n    maxTokens: 8192\n", 1)
	document += "  pi:\n    packageOpTimeoutSeconds: 900\n"
	h, worker, mgr, _ := piMirrorRig(t, document)
	if err := h.mirrorHeadlessRuntimeConfig(context.Background(), worker, backend.RuntimePI, mgr, nil, map[string]any{}); err != nil {
		t.Fatalf("mirror: %v", err)
	}
	if got := worker.Spec.Env["AGENTTEAMS_PI_MODEL_WIRE"]; got != "openai-responses" {
		t.Fatalf("AGENTTEAMS_PI_MODEL_WIRE = %q", got)
	}
	if got := worker.Spec.Env["AGENTTEAMS_MODEL_MAX_TOKENS"]; got != "8192" {
		t.Fatalf("AGENTTEAMS_MODEL_MAX_TOKENS = %q", got)
	}
	if got := worker.Spec.Env["AGENTTEAMS_PI_PACKAGE_OP_TIMEOUT_SECONDS"]; got != "900" {
		t.Fatalf("AGENTTEAMS_PI_PACKAGE_OP_TIMEOUT_SECONDS = %q", got)
	}
}

const headlessDSHRuntimeYAML = `apiVersion: agentteams.io/v1beta1
kind: MemberRuntimeConfig
metadata:
  generation: 1
member:
  name: dsh-lab-lead
  runtimeName: dsh-lab-lead
  runtime: deepseek-harness
  role: worker
storage:
  memberPrefix: agents/dsh-lab-lead
desired:
  model:
    providerId: agentteams-gateway
    model: qwen3.6-27b-fp8
    gatewayUrl: https://gateway.example:7113
    input:
    - text
`

func TestMemberConfigDSHPromptWriteIsNextTurn(t *testing.T) {
	store := ossfake.NewMemory()
	if err := store.PutObject(context.Background(), "agents/dsh-lab-lead/runtime/runtime.yaml", []byte(headlessDSHRuntimeYAML)); err != nil {
		t.Fatal(err)
	}
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "dsh-lab-lead", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Runtime: "deepseek-harness", Model: "qwen3.6-27b-fp8"},
	}
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithRuntimeObjects(worker).Build()
	reg := runtimeconfig.NewRegistry()
	reg.Register(deepseek.New())
	h := NewMemberConfigHandler(k8s, "default", "embedded", nil, nil, store, reg, "openclaw")
	h.execBackend = func(context.Context, string) (runtimeconfig.ExecBackend, error) { return newMemberExec(), nil }

	rec := httptest.NewRecorder()
	h.putConfig(rec, adminCaller(codingCliRequest(http.MethodPut, "/api/members/dsh-lab-lead/config",
		`{"patch":{"prompt":{"identity":"new identity"}}}`, "name", "dsh-lab-lead")))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT config status=%d body=%s", rec.Code, rec.Body.String())
	}
	res := decodeJSON(t, rec.Body.String())
	if pr, _ := res["pendingRestart"].([]interface{}); len(pr) != 0 {
		t.Fatalf("pendingRestart=%v, want empty for a next-turn DSH prompt write", res["pendingRestart"])
	}
	if res["applied"] != "applied" {
		t.Fatalf("applied=%v, want applied", res["applied"])
	}

	rec = httptest.NewRecorder()
	h.getConfig(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/members/dsh-lab-lead/config", "", "name", "dsh-lab-lead")))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET config status=%d body=%s", rec.Code, rec.Body.String())
	}
	var st struct {
		Applied        string   `json:"applied"`
		PendingRestart []string `json:"pendingRestart"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode config: %v", err)
	}
	if st.Applied != "applied" || len(st.PendingRestart) != 0 {
		t.Fatalf("GET config applied=%q pendingRestart=%v, want applied/[]", st.Applied, st.PendingRestart)
	}

	var got v1beta1.Worker
	if err := k8s.Get(context.Background(), client.ObjectKey{Name: "dsh-lab-lead", Namespace: "default"}, &got); err != nil {
		t.Fatalf("read worker: %v", err)
	}
	if got.Spec.Identity != "new identity" {
		t.Fatalf("worker spec identity=%q, want mirrored prompt", got.Spec.Identity)
	}
}
