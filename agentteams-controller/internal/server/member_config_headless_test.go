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
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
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
