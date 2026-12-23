package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/secureenv"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func startBinding(t *testing.T, s *secureInputs, provider, field string) func(string) string {
	t.Helper()
	payload := map[string]string{"recipient": siAdmin.MatrixUserID, "name": "demo", "provider": provider, "field": field}
	w := siCall(s, siManager, "POST", "", "", payload)
	if w.Code != 201 {
		t.Fatal(w.Code, w.Body)
	}
	obj := decodeObject(w.Body.Bytes())
	if obj["target"] != "demo · "+field {
		t.Fatal(obj)
	}
	id := textField(obj["id"])
	pub := textField(decodeObject(siCall(s, siAdmin, "GET", id, "", nil).Body.Bytes())["publicKey"])
	return func(v string) string {
		r := siCall(s, siAdmin, "POST", id, "submit", siEncrypt(t, id, pub, v))
		if strings.Contains(r.Body.String(), v) || strings.Contains(siCall(s, siManager, "GET", id, "", nil).Body.String(), v) {
			t.Fatal("leaked value")
		}
		return textField(decodeObject(r.Body.Bytes())["status"])
	}
}

func TestInputBindings(t *testing.T) {
	ctx := context.Background()
	scheme := newServerTestScheme(t)
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	w := &v1.Worker{}
	w.Name = "demo"
	w.Namespace = "default"
	w.UID = "original"
	w.Spec.Env = map[string]string{"PUBLIC": "keep"}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(w).Build()
	g := &assetGateway{responses: map[string]any{"GET providers/demo": map[string]any{"name": "demo", "type": "other", "tokens": []string{"old"}}}}
	h := &gatewayAssets{gateway: g, resources: NewResourceHandler(c, "default", nil, "", nil).WithOSS(ossfake.NewMemory()), gatewayURL: "http://gateway.test"}
	s := testSecureInputs(t, h)
	for _, field := range []string{"PATH", "PUBLIC", "BAD=KEY", "AGENTTEAMS_AUTH_TOKEN"} {
		if siCall(s, siManager, "POST", "", "", map[string]string{"name": "demo", "provider": "agent-env", "recipient": siAdmin.MatrixUserID, "field": field}).Code < 400 {
			t.Fatal(field)
		}
	}
	stale := startBinding(t, s, "agent-env", "API_KEY")
	for _, k := range []string{"API_KEY", "SERVICE_TOKEN", "API_KEY"} {
		if status := startBinding(t, s, "agent-env", k)(" value " + k); status != "saved" {
			t.Fatal(status)
		}
	}
	if status := stale("stale-input"); status != "conflict" {
		t.Fatal(status)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(w), w); err != nil {
		t.Fatal(err)
	}
	secret, err := secureenv.Read(ctx, c, w.Namespace, w.Name, w.UID, w.Spec.SecureEnvRevision)
	if err != nil || len(secret.Data) != 2 || string(secret.Data["API_KEY"]) != " value API_KEY" || len(w.Spec.Env) != 1 {
		t.Fatal("incorrect private env", err)
	}
	get := httptest.NewRequest("GET", "/", nil)
	get.SetPathValue("name", "demo")
	detail := httptest.NewRecorder()
	h.resources.GetWorker(detail, get)
	var response WorkerResponse
	if detail.Code != 200 || json.Unmarshal(detail.Body.Bytes(), &response) != nil ||
		strings.Join(response.SecureEnvKeys, ",") != "API_KEY,SERVICE_TOKEN" ||
		len(response.Env) != 1 || strings.Contains(detail.Body.String(), " value ") {
		t.Fatal("expected only private names on worker detail", detail.Code)
	}
	req := httptest.NewRequest("PUT", "/", strings.NewReader(`{"env":{"API_KEY":"shadow"}}`))
	req.SetPathValue("name", "demo")
	rec := httptest.NewRecorder()
	h.resources.UpdateWorker(rec, req)
	if rec.Code != 409 {
		t.Fatal("ordinary update shadowed secret", rec.Code)
	}
	if _, err := secureenv.Read(ctx, c, w.Namespace, w.Name, "replaced", w.Spec.SecureEnvRevision); err == nil {
		t.Fatal("wrong owner")
	}
	if status := startBinding(t, s, "model-key", "apiKey")("model-value"); status != "saved" {
		t.Fatal(status)
	}
	if g.payloads["PUT providers/demo"]["tokens"].([]any)[0] != "model-value" {
		t.Fatal("wrong model credential")
	}
	model := startBinding(t, s, "model-key", "apiKey")
	g.responses["GET providers/demo"] = map[string]any{"name": "demo", "type": "changed"}
	if model("stale-model") != "conflict" {
		t.Fatal("changed model")
	}
	record := &managedMCP{Name: "demo", Managed: true, Transport: "streaminghttp", Connection: mcpConnection{Kind: "proxy", BackendURL: "https://docs.example.test/mcp", Transport: "streaminghttp", Timeout: 5000, Auth: mcpAuth{Type: "none"}}}
	record.Probe.Name, record.Probe.Key = "probe", "probe-key"
	if err := h.writeMCP(ctx, record); err != nil {
		t.Fatal(err)
	}
	if status := startBinding(t, s, "mcp-header", "X-Demo")("header-value"); status != "saved" {
		t.Fatal(status)
	}
	r, err := h.readMCP(ctx, "demo")
	if err != nil || len(r.Connection.Headers) != 1 || r.Connection.Headers[0].Value != "header-value" {
		t.Fatal("missing header")
	}
	public, _ := json.Marshal(publicMCP(r))
	if strings.Contains(string(public), "header-value") {
		t.Fatal("leaked header")
	}
}
