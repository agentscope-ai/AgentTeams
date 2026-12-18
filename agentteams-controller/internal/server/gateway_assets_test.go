package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type assetGateway struct {
	gateway.Client
	calls     []string
	responses map[string]any
	fail      string
	payloads  map[string]map[string]any
}

func (g *assetGateway) ManageMCP(_ context.Context, method, path string, body any) (any, error) {
	if payload, ok := body.(map[string]any); ok {
		if g.payloads == nil {
			g.payloads = map[string]map[string]any{}
		}
		g.payloads[method+" "+path] = payload
	}
	g.calls = append(g.calls, method+" "+path)
	if method+" "+path == g.fail {
		return nil, assetError(502, "gateway unavailable")
	}
	if value, ok := g.responses[method+" "+path]; ok {
		return value, nil
	}
	if path == "/v1/wasm-plugins/transformer" {
		return map[string]any{"imageRepository": "oci://transformer"}, nil
	}
	return nil, nil
}

func (g *assetGateway) ManageAI(_ context.Context, method, resource, name string, body json.RawMessage) ([]byte, int, error) {
	if len(body) > 0 {
		if g.payloads == nil {
			g.payloads = map[string]map[string]any{}
		}
		g.payloads[method+" "+resource+"/"+name] = decodeObject(body)
	}
	g.calls = append(g.calls, method+" "+resource+"/"+name)
	if method+" "+resource+"/"+name == g.fail {
		return nil, 502, nil
	}
	if value, ok := g.responses[method+" "+resource+"/"+name]; ok {
		data, _ := json.Marshal(map[string]any{"data": value})
		return data, 200, nil
	}
	if resource == "routes" && method == "GET" {
		return []byte(`{"data":[]}`), 200, nil
	}
	return []byte(`{"data":{"name":"example"}}`), 200, nil
}

func TestGatewayModelUpdatePreservesStoredCredential(t *testing.T) {
	g := &assetGateway{responses: map[string]any{"GET providers/example": map[string]any{"name": "example", "type": "openai", "rawConfigs": map[string]any{"apiTokens": []string{"stored-secret"}}}}}
	w := assetRequest(t, &gatewayAssets{gateway: g}, "models", `{"action":"save","update":true,"input":{"name":"example","rawConfigs":{"modelMapping":{"alias":"model"}}}}`)
	tokens, _ := g.payloads["PUT providers/example"]["tokens"].([]any)
	if w.Code != 200 || len(tokens) != 1 || tokens[0] != "stored-secret" || strings.Contains(w.Body.String(), "stored-secret") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestGatewayModelProbeUsesStoredEndpointAndCredential(t *testing.T) {
	t.Setenv("MODEL_PROBE_ALLOW_PRIVATE_NETWORK", "1")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer stored-secret" || r.URL.Path != "/v1/chat/completions" {
			t.Error("wrong upstream credential or path")
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] != "real-model" {
			t.Error("model alias was not resolved")
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"OK"}}]}`))
	}))
	defer upstream.Close()
	g := &assetGateway{responses: map[string]any{"GET providers/example": map[string]any{"name": "example", "type": "openai", "tokens": []string{"stored-secret"}, "rawConfigs": map[string]any{"openaiCustomUrl": upstream.URL + "/v1", "modelMapping": map[string]string{"team-chat": "real-model"}}}}}
	w := assetRequest(t, &gatewayAssets{gateway: g}, "models", `{"action":"probe","input":{"providerName":"example","model":"team-chat","baseUrl":"http://attacker","token":"injected"}}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"success":true`) || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestManagedMCPRevokeFailureRemainsDurableAndCannotRegrantOnSave(t *testing.T) {
	store := ossfake.NewMemory()
	mcpPutRegistry(t, store, "docs", `{"name":"docs","managed":true,"url":"http://gateway.test/mcp-servers/docs","transport":"streaminghttp","gatewayState":"ready","authorizedWorkers":["a"],"connection":{"kind":"proxy"},"verification":{"success":true}}`)
	g := &assetGateway{fail: "DELETE /v1/mcpServer/consumers"}
	h := &gatewayAssets{gateway: g, resources: NewResourceHandler(nil, "default", nil, "", nil).WithOSS(store)}
	w := assetRequest(t, h, "mcps", `{"action":"unbind","name":"docs","worker":"a"}`)
	data, _ := store.GetObject(context.Background(), "mcp-servers/docs.json")
	var record managedMCP
	_ = json.Unmarshal(data, &record)
	if !strings.Contains(w.Body.String(), `"success":false`) || !contains(record.PendingRemovalWorkers, "a") {
		t.Fatalf("%s %s", w.Body.String(), data)
	}
}

func TestManagedMCPVerificationDiscoversToolsWithoutBusinessCall(t *testing.T) {
	methods := []string{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		method := textField(body["method"])
		methods = append(methods, method)
		if r.Header.Get("Authorization") != "Bearer probe-secret" {
			t.Error("probe credential missing")
		}
		if method == "notifications/initialized" {
			w.WriteHeader(202)
			return
		}
		var result any = map[string]any{"tools": []any{map[string]any{"name": "read", "description": "credential: probe-secret", "inputSchema": map[string]any{"type": "object"}}}}
		if method == "initialize" {
			result = map[string]any{"protocolVersion": "2025-03-26", "serverInfo": map[string]any{"name": "test", "version": "1"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": body["id"], "result": result})
	}))
	defer upstream.Close()
	record := &managedMCP{URL: upstream.URL, Connection: mcpConnection{Timeout: 1000}, Transport: "streaminghttp"}
	record.Probe.Key = "probe-secret"
	result := verifyMCP(context.Background(), record, "", nil)
	data, _ := json.Marshal(result)
	if result["success"] != true || strings.Join(methods, ",") != "initialize,notifications/initialized,tools/list" || strings.Contains(string(data), "probe-secret") {
		t.Fatalf("%s calls=%v", data, methods)
	}
}

func TestUnsupportedGatewayAllowsCRFallbackOnlyForCapabilityError(t *testing.T) {
	for _, resource := range []string{"models", "mcps"} {
		w := assetRequest(t, &gatewayAssets{}, resource, `{"action":"capabilities"}`)
		if w.Code != 501 || !strings.Contains(w.Body.String(), `"fallbackAllowed":true`) {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	g := &assetGateway{fail: "POST providers/"}
	w := assetRequest(t, &gatewayAssets{gateway: g}, "models", `{"action":"save","input":{"name":"example","type":"openai","tokens":["secret"]}}`)
	if w.Code != 502 || !strings.Contains(w.Body.String(), `"fallbackAllowed":false`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func assetRequest(t *testing.T, h *gatewayAssets, resource, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", "/", strings.NewReader(body))
	r.SetPathValue("asset", resource)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestGatewayModelSaveOwnsRouteCreation(t *testing.T) {
	g := &assetGateway{}
	h := &gatewayAssets{gateway: g}
	w := assetRequest(t, h, "models", `{"action":"save","input":{"name":"example","type":"openai","tokens":["secret"],"rawConfigs":{"modelMapping":{"team-chat":"real-model"}}}}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ready":true`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if strings.Join(g.calls, ",") != "POST providers/,GET routes/,POST routes/" {
		t.Fatalf("calls=%v", g.calls)
	}
	if strings.Contains(w.Body.String(), "secret") {
		t.Fatal("credential leaked")
	}
}

func TestGatewayModelRouteFailureIsNotSuccess(t *testing.T) {
	g := &assetGateway{fail: "POST routes/"}
	w := assetRequest(t, &gatewayAssets{gateway: g}, "models", `{"action":"save","input":{"name":"example","type":"openai","tokens":["secret"],"rawConfigs":{"modelMapping":{"team-chat":"real-model"}}}}`)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "route") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestManagedMCPBackendServiceSource(t *testing.T) {
	for _, tc := range []struct{ endpoint, kind, domain, prefix string }{
		{"http://10.1.2.3:8765/mcp", "static", "10.1.2.3:8765", "/"},
		{"https://10.1.2.3/team/mcp", "static", "10.1.2.3:443", "/team"},
		{"http://backend.test:8765/mcp", "dns", "backend.test", "/"},
		{"https://backend.test/team", "dns", "backend.test", "/team"},
		{"http://10.1.2.3:8765", "static", "10.1.2.3:8765", "/"},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			g := &assetGateway{responses: map[string]any{}}
			h := &gatewayAssets{gateway: g}
			record := &managedMCP{Name: "docs", Connection: mcpConnection{Kind: "proxy", BackendURL: tc.endpoint}}
			for _, op := range []string{"POST /v1/service-sources", "PUT /v1/service-sources/at-mcp-docs"} {
				if err := h.applyMCP(t.Context(), record); err != nil {
					t.Fatal(err)
				}
				source := g.payloads[op]
				if source["type"] != tc.kind || source["domain"] != tc.domain {
					t.Fatalf("unexpected service source for %s: %v", op, source)
				}
				prefix := g.payloads["PUT /v1/mcpServer"]["directRouteConfig"].(map[string]any)["path"]
				if prefix != tc.prefix {
					t.Fatalf("got route prefix %q, want %q", prefix, tc.prefix)
				}
				service := g.payloads["PUT /v1/mcpServer"]["services"].([]any)[0].(map[string]any)
				if service["name"] != "at-mcp-docs."+tc.kind || service["port"] != source["port"] {
					t.Fatalf("unexpected route: %v", service)
				}
				g.responses["GET /v1/service-sources/at-mcp-docs"] = map[string]any{"type": "dns", "domain": "old.test"}
			}
		})
	}
}

func TestManagedMCPUsesSameRegistryAndHidesSecrets(t *testing.T) {
	store := ossfake.NewMemory()
	g := &assetGateway{}
	h := &gatewayAssets{gateway: g, resources: NewResourceHandler(nil, "default", nil, "", nil).WithOSS(store), gatewayURL: "http://gateway.test"}
	w := assetRequest(t, h, "mcps", `{"action":"save","input":{"name":"docs","connection":{"kind":"proxy","backendUrl":"http://backend.test/mcp","transport":"streaminghttp","auth":{"type":"bearer","secret":"upstream-secret"},"headers":[],"query":[],"tools":[],"timeout":15000}}}`)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "upstream-secret") || strings.Contains(w.Body.String(), `"probe"`) {
		t.Fatal("secret exposed")
	}
	if !strings.Contains(w.Body.String(), `gateway.test/mcp-servers/docs/mcp`) {
		t.Fatal("gateway URL must include the Streamable HTTP endpoint")
	}
	data, err := store.GetObject(context.Background(), "mcp-servers/docs.json")
	if err != nil || !strings.Contains(string(data), "upstream-secret") {
		t.Fatal("registry missing credentials")
	}
	if !strings.Contains(strings.Join(g.calls, ","), "PUT /v1/mcpServer") {
		t.Fatal(g.calls)
	}
}

func TestManagedMCPBindOnlyRequestedWorkerAndPreservesOtherServers(t *testing.T) {
	store := ossfake.NewMemory()
	mcpPutRegistry(t, store, "docs", `{"name":"docs","managed":true,"url":"http://gateway.test/mcp-servers/docs","transport":"streaminghttp","gatewayState":"ready","authorizedWorkers":["b"],"connection":{"kind":"proxy"},"verification":{"success":true}}`)
	k := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(mcpTestWorker("a", "", "other"), mcpTestWorker("b", "")).Build()
	g := &assetGateway{}
	h := &gatewayAssets{gateway: g, resources: NewResourceHandler(k, "default", nil, "", nil).WithOSS(store)}
	w := assetRequest(t, h, "mcps", `{"action":"bind","name":"docs","worker":"a"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	var a, b v1beta1.Worker
	_ = k.Get(context.Background(), client.ObjectKey{Name: "a", Namespace: "default"}, &a)
	_ = k.Get(context.Background(), client.ObjectKey{Name: "b", Namespace: "default"}, &b)
	if len(a.Spec.McpServers) != 2 || len(b.Spec.McpServers) != 0 {
		t.Fatalf("a=%v b=%v", a.Spec.McpServers, b.Spec.McpServers)
	}
	if a.Spec.McpServers[1].Transport != "http" {
		t.Fatal("asset streaminghttp must map to CRD http transport")
	}
	if len(g.calls) != 1 {
		t.Fatalf("per-Worker binding touched other workers: %v", g.calls)
	}
}

func TestManagedMCPGrantFailureKeepsWorkerConfig(t *testing.T) {
	store := ossfake.NewMemory()
	mcpPutRegistry(t, store, "docs", `{"name":"docs","managed":true,"url":"http://gateway.test/mcp-servers/docs","transport":"streaminghttp","gatewayState":"ready","authorizedWorkers":[],"connection":{"kind":"proxy"},"verification":{"success":true}}`)
	k := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(mcpTestWorker("a", "", "other")).Build()
	h := &gatewayAssets{gateway: &assetGateway{fail: "PUT /v1/mcpServer/consumers"}, resources: NewResourceHandler(k, "default", nil, "", nil).WithOSS(store)}
	w := assetRequest(t, h, "mcps", `{"action":"bind","name":"docs","worker":"a"}`)
	var a v1beta1.Worker
	_ = k.Get(context.Background(), client.ObjectKey{Name: "a", Namespace: "default"}, &a)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"success":false`) || len(a.Spec.McpServers) != 1 {
		t.Fatalf("%d %s %v", w.Code, w.Body.String(), a.Spec.McpServers)
	}
}

func TestManagedMCPRequiresVerificationBeforeGrant(t *testing.T) {
	store := ossfake.NewMemory()
	mcpPutRegistry(t, store, "docs", `{"name":"docs","managed":true,"gatewayState":"ready","authorizedWorkers":[],"connection":{"kind":"proxy"}}`)
	g := &assetGateway{}
	w := assetRequest(t, &gatewayAssets{gateway: g, resources: NewResourceHandler(nil, "default", nil, "", nil).WithOSS(store)}, "mcps", `{"action":"bind","name":"docs","worker":"a"}`)
	if w.Code != 409 || len(g.calls) > 0 {
		t.Fatalf("%d calls=%v", w.Code, g.calls)
	}
}

func TestManagedMCPBindVerifiesSameWorkerAndRefreshesItsGrant(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		ready  bool
	}{
		{"healthy", http.StatusOK, true},
		{"stale grant", http.StatusForbidden, true},
		{"persistent denial", http.StatusForbidden, false},
		{"upstream unavailable", http.StatusServiceUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer actual-worker-key" {
					t.Error("bind verification did not use the saved Worker identity")
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				var result any
				switch body["method"] {
				case "initialize":
					if attempt := probes.Add(1); tc.status != http.StatusOK && (attempt == 1 || !tc.ready) {
						w.WriteHeader(tc.status)
						return
					}
					result = map[string]any{"protocolVersion": "2025-03-26", "serverInfo": map[string]any{"name": "fixture"}}
				case "notifications/initialized":
					w.WriteHeader(202)
					return
				case "tools/list":
					result = map[string]any{"tools": []any{}}
				default:
					t.Errorf("unexpected business method: %v", body["method"])
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": body["id"], "result": result})
			}))
			defer upstream.Close()
			store := ossfake.NewMemory()
			mcpPutRegistry(t, store, "docs", `{"name":"docs","managed":true,"url":"`+upstream.URL+`/mcp-servers/docs/mcp","transport":"streaminghttp","gatewayState":"ready","authorizedWorkers":["b"],"connection":{"kind":"proxy"},"verification":{"success":true}}`)
			k := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(mcpTestWorker("a", ""), mcpTestWorker("b", "")).Build()
			g := &assetGateway{}
			h := &gatewayAssets{gateway: g, gatewayURL: upstream.URL, resources: NewResourceHandler(k, "default", nil, "", nil).WithOSS(store),
				workerKey: func(_ context.Context, name string) (string, error) {
					if name != "a" {
						t.Errorf("wrong Worker: %s", name)
					}
					return "actual-worker-key", nil
				}}
			w := assetRequest(t, h, "mcps", `{"action":"bind","name":"docs","worker":"a"}`)
			body := decodeObject(w.Body.Bytes())
			wantCalls := 1
			if tc.status == http.StatusForbidden {
				wantCalls = 2
			}
			if w.Code != 200 || body["success"] != true || body["verified"] != tc.ready || len(g.calls) != wantCalls || probes.Load() != int32(wantCalls) {
				t.Fatalf("response=%s calls=%v probes=%d", w.Body.String(), g.calls, probes.Load())
			}
			if strings.Contains(w.Body.String(), "actual-worker-key") {
				t.Fatal("credential leaked")
			}
		})
	}
}

func TestGatewayModelUpdatePrefersManagedRouteOverOtherProviderRoute(t *testing.T) {
	upstream := []any{map[string]any{"provider": "example"}}
	managed := map[string]any{"name": "agentteams-example", "upstreams": upstream}
	other := map[string]any{"name": "example", "upstreams": upstream}
	for _, routes := range [][]any{{other, managed}, {managed, other}} {
		g := &assetGateway{responses: map[string]any{"GET routes/": routes, "GET routes/agentteams-example": managed}}
		h := &gatewayAssets{gateway: g}
		name, err := h.ensureModelRoute(t.Context(), "example", map[string]any{"name": "example", "rawConfigs": map[string]any{"modelMapping": map[string]any{"new": "new"}}}, nil, false)
		if err != nil || name != "agentteams-example" || g.payloads["PUT routes/agentteams-example"] == nil || g.payloads["PUT routes/example"] != nil {
			t.Fatalf("name=%s calls=%v err=%v", name, g.calls, err)
		}
	}
}

func TestGatewayModelSaveKeepsRouteOnlyAliases(t *testing.T) {
	const managed = "agentteams-example"
	route := map[string]any{
		"name": managed,
		"modelPredicates": []any{
			map[string]any{"matchType": "EQUAL", "matchValue": "general"},
			map[string]any{"matchType": "EQUAL", "matchValue": "route-only"},
			map[string]any{"matchType": "EQUAL", "matchValue": "override"},
			map[string]any{"matchType": "PRE", "matchValue": "family-"},
			map[string]any{"matchType": "EQUAL", "matchValue": "removed"},
		},
		"upstreams": []any{map[string]any{
			"provider": "example", "weight": 100,
			"modelMapping": map[string]any{"general": "previous", "route-only": "custom", "override": "route-target", "family-*": "family", "removed": "old"},
		}},
		"authConfig": map[string]any{"allowedConsumers": []string{"worker-fixture"}},
	}
	g := &assetGateway{responses: map[string]any{
		"GET providers/example": map[string]any{
			"name": "example", "type": "openai", "tokens": []string{"synthetic-key"},
			"rawConfigs": map[string]any{"modelMapping": map[string]any{"general": "previous", "override": "provider-target", "removed": "old"}},
		},
		"GET routes/":           []any{route},
		"GET routes/" + managed: route,
	}}
	body := `{"action":"save","update":true,"input":{"name":"example","rawConfigs":{"modelMapping":{"general":"replacement","new":"new","override":"provider-target"}}}}`
	w := assetRequest(t, &gatewayAssets{gateway: g}, "models", body)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	saved := g.payloads["PUT routes/"+managed]
	consumers, _ := object(saved["authConfig"])["allowedConsumers"].([]any)
	if !reflect.DeepEqual(consumers, []any{"worker-fixture"}) {
		t.Fatalf("route authorization changed: %v", consumers)
	}
	upstream := object(saved["upstreams"].([]any)[0])
	got := object(upstream["modelMapping"])
	want := map[string]any{"general": "replacement", "new": "new", "route-only": "custom", "override": "route-target", "family-*": "family"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("route mappings: got %v, want %v", got, want)
	}
	predicates := map[string]string{}
	for _, raw := range saved["modelPredicates"].([]any) {
		p := object(raw)
		predicates[textField(p["matchValue"])] = textField(p["matchType"])
	}
	if want := (map[string]string{"general": "EQUAL", "new": "EQUAL", "route-only": "EQUAL", "override": "EQUAL", "family-": "PRE"}); !reflect.DeepEqual(predicates, want) {
		t.Fatalf("route predicates: got %v, want %v", predicates, want)
	}
}
