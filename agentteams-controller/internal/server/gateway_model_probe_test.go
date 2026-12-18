package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRedactedModelConnectionProbe(t *testing.T) {
	for _, tc := range []struct {
		name   string
		input  string
		status int
	}{
		{"dashboard", `{"action":"probe","input":{"providerName":"saved","model":"alias","baseUrl":"http://untrusted.test","token":"untrusted"}}`, 200},
		{"manager", `{"action":"verify","name":"saved","model":"alias"}`, 200},
		{"rejected key", `{"action":"verify","name":"saved","model":"alias"}`, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &assetGateway{responses: map[string]any{
				"GET providers/saved": map[string]any{"name": "saved", "type": "openai", "tokenCount": 1,
					"rawConfigs": map[string]any{"modelMapping": map[string]string{"alias": "fixture-model"}}},
			}}
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fixture-gateway-key" {
					t.Error("wrong gateway credential")
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["model"] != "fixture-model" {
					t.Error("saved alias was not resolved")
				}
				if !strings.HasPrefix(r.URL.Path, "/_agentteams/model-probe/") || !strings.HasSuffix(r.URL.Path, "/v1/chat/completions") {
					t.Error("probe used a shared gateway path")
				}
				if calls.Add(1) == 1 {
					// A response from a catch-all route cannot verify this provider.
					_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"unrelated model"}}]}`))
					return
				}
				w.Header().Set(modelProbeRouteHeader, r.Header.Get(modelProbeRouteHeader))
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"private response"}}]}`))
			}))
			defer upstream.Close()
			h := &gatewayAssets{gateway: g, gatewayURL: upstream.URL,
				modelProbeKey: func(context.Context, string) (string, error) { return "fixture-gateway-key", nil }}
			w := assetRequest(t, h, "models", tc.input)
			var result struct {
				Success bool
				Message string
				Scope   string
			}
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 200 || result.Scope != "saved_connection" || result.Success != (tc.status == 200) {
				t.Fatalf("unexpected response: %d %s", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "private response") || strings.Contains(w.Body.String(), "fixture-gateway-key") {
				t.Fatal("probe passed through private upstream data")
			}
			route := g.payloads["POST routes/"]
			upstreams, _ := route["upstreams"].([]any)
			if len(upstreams) != 1 || object(upstreams[0])["provider"] != "saved" {
				t.Fatalf("probe route was not pinned to saved provider: %v", route)
			}
			if !contains(g.calls, "DELETE routes/"+textField(route["name"])) {
				t.Fatal("probe route was not removed")
			}
			if calls.Load() != 2 {
				t.Fatal("probe did not wait for its own route")
			}
		})
	}
}
