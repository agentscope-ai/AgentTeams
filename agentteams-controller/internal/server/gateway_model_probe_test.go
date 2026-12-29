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
					// Higress has not yet installed the temporary route.
					w.WriteHeader(http.StatusNotFound)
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

func TestSavedModelProbeRecreatesUnmatchedRouteOnce(t *testing.T) {
	g := &assetGateway{}
	var first atomic.Value
	var paid atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(modelProbeRouteHeader)
		if id == "" || !strings.Contains(r.URL.Path, "/"+id+"/") {
			t.Error("probe identity missing")
		}
		first.CompareAndSwap(nil, id)
		if first.Load() == id {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		paid.Add(1)
		w.Header().Set(modelProbeRouteHeader, id)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":"credit_balance_exhausted","type":"insufficient_quota","message":"private upstream detail"}}`))
	}))
	defer upstream.Close()
	h := &gatewayAssets{gateway: g, gatewayURL: upstream.URL, modelProbeKey: func(context.Context, string) (string, error) { return "fixture", nil }}
	result, err := h.probeSavedModel(t.Context(), "saved", "model", map[string]any{"model": "model"})
	if err != nil {
		t.Fatal(err)
	}
	data := object(result)
	if paid.Load() != 1 || data["success"] != false || data["code"] != "insufficient_quota" || strings.Contains(textField(data["message"]), "private") {
		t.Fatalf("unexpected result %v, matched calls %d", result, paid.Load())
	}
	if len(g.calls) != 4 || g.calls[0] != "POST routes/" || g.calls[2] != "POST routes/" || !strings.HasSuffix(g.calls[1], first.Load().(string)) || !strings.HasPrefix(g.calls[3], "DELETE routes/") || g.calls[1] == g.calls[3] {
		t.Fatalf("unexpected route lifecycle: %v", g.calls)
	}
}

func TestSavedModelProbeNeverReplaysAmbiguousResponse(t *testing.T) {
	for _, status := range []int{200, 401, 404, 429, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"unrelated model"}}]}`))
			}))
			defer upstream.Close()
			g := &assetGateway{}
			h := &gatewayAssets{gateway: g, gatewayURL: upstream.URL, modelProbeKey: func(context.Context, string) (string, error) { return "fixture", nil }}
			_, err := h.probeSavedModel(t.Context(), "saved", "model", map[string]any{})
			if err == nil || calls.Load() != 1 || len(g.calls) != 2 || !strings.HasPrefix(g.calls[1], "DELETE routes/") {
				t.Fatalf("err=%v calls=%d operations=%v", err, calls.Load(), g.calls)
			}
		})
	}
}

func TestModelQuotaExhausted(t *testing.T) {
	for _, tc := range []struct {
		code, kind string
		want       bool
	}{
		{"credit_balance_exhausted", "", true},
		{"insufficient_quota", "", true},
		{"", "insufficient_quota", true},
		{"rate_limit_exceeded", "tokens", false},
		{"", "", false},
	} {
		if got := modelQuotaExhausted(map[string]any{"error": map[string]any{"code": tc.code, "type": tc.kind}}); got != tc.want {
			t.Errorf("code %q type %q: %v", tc.code, tc.kind, got)
		}
	}
}
