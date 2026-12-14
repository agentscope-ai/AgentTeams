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
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig/pi"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
