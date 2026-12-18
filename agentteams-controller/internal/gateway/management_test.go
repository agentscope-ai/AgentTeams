package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestManageProviderProtectsRouteReferences(t *testing.T) {
	for _, tt := range []struct {
		name, method, route, body string
		blocked                   bool
	}{
		{
			name: "remove primary upstream target", method: http.MethodPut, blocked: true,
			route: `{"upstreams":[{"provider":"bailian","modelMapping":{"chat":"qwen-old"}}]}`,
			body:  `{"rawConfigs":{"modelMapping":{"chat":"qwen-new"}}}`,
		},
		{
			name: "remove fallback upstream target", method: http.MethodPut, blocked: true,
			route: `{"upstreams":[{"provider":"other"}],"fallbackConfig":{"enabled":true,"upstreams":[{"provider":"bailian","modelMapping":{"chat":"qwen-old"}}]}}`,
			body:  `{"rawConfigs":{"modelMapping":{"chat":"qwen-new"}}}`,
		},
		{
			name: "remove inherited route alias", method: http.MethodPut, blocked: true,
			route: `{"upstreams":[{"provider":"bailian"}],"modelPredicates":[{"matchType":"PRE","matchValue":"ch"}]}`,
			body:  `{"rawConfigs":{"modelMapping":{"different-alias":"qwen-old"}}}`,
		},
		{
			name: "retarget an inherited alias", method: http.MethodPut,
			route: `{"upstreams":[{"provider":"bailian"}],"modelPredicates":[{"matchType":"EQUAL","matchValue":"chat"}]}`,
			body:  `{"rawConfigs":{"modelMapping":{"chat":"qwen-new"}}}`,
		},
		{
			name: "remove literal model selected by a route", method: http.MethodPut, blocked: true,
			route: `{"upstreams":[{"provider":"bailian"}],"modelPredicates":[{"matchType":"EQUAL","matchValue":"qwen-old"}]}`,
			body:  `{"rawConfigs":{"modelMapping":{"chat":"qwen-new"}}}`,
		},
		{
			name: "redirect literal model through a new alias", method: http.MethodPut,
			route: `{"upstreams":[{"provider":"bailian"}],"modelPredicates":[{"matchType":"EQUAL","matchValue":"qwen-old"}]}`,
			body:  `{"rawConfigs":{"modelMapping":{"chat":"qwen-new","qwen-old":"qwen-new"}}}`,
		},
		{
			name: "identical model in a different provider", method: http.MethodPut,
			route: `{"upstreams":[{"provider":"other","modelMapping":{"chat":"qwen-old"}}]}`,
			body:  `{"rawConfigs":{"modelMapping":{}}}`,
		},
		{
			name: "change connection settings without removing mappings", method: http.MethodPut,
			route: `{"upstreams":[{"provider":"bailian","modelMapping":{"chat":"qwen-old"}}]}`,
			body:  `{"rawConfigs":{"providerTimeout":120,"modelMapping":{"chat":"qwen-old"}}}`,
		},
		{
			name: "delete a provider still referenced by fallback", method: http.MethodDelete, blocked: true,
			route: `{"upstreams":[{"provider":"other"}],"fallbackConfig":{"enabled":true,"upstreams":[{"provider":"bailian"}]}}`,
		},
		{
			name: "delete an unreferenced provider", method: http.MethodDelete,
			route: `{"upstreams":[{"provider":"other"}]}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			providerWritten := false
			client := newGatewayTestClient(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST /system/init", "POST /session/login":
					http.SetCookie(w, &http.Cookie{Name: "session", Value: "test"})
				case "GET /v1/ai/providers/bailian":
					_, _ = w.Write([]byte(`{"data":{"name":"bailian","rawConfigs":{"modelMapping":{"chat":"qwen-old"}}}}`))
				case "GET /v1/ai/routes":
					_, _ = w.Write([]byte(`{"data":[{"name":"production-route"}]}`))
				case "GET /v1/ai/routes/production-route":
					_, _ = w.Write([]byte(`{"data":` + tt.route + `}`))
				case "PUT /v1/ai/providers/bailian", "DELETE /v1/ai/providers/bailian":
					providerWritten = true
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			c := NewHigressClient(Config{ConsoleURL: "http://higress.test"}, client)
			_, _, err := c.ManageAI(t.Context(), tt.method, "providers", "bailian", json.RawMessage(tt.body))
			var conflict *ModelRouteConflict
			if tt.blocked {
				if !errors.As(err, &conflict) || len(conflict.References) != 1 || conflict.References[0].Route != "production-route" {
					t.Fatalf("expected route reference conflict, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if providerWritten == tt.blocked {
				t.Fatalf("provider written = %t, blocked = %t", providerWritten, tt.blocked)
			}
		})
	}
}

func TestManageProviderProvisionsCustomEndpointAfterInstallation(t *testing.T) {
	for _, tc := range []struct{ host, kind string }{{"api.example.com", "dns"}, {"192.0.2.10", "static"}} {
		t.Run(tc.kind, func(t *testing.T) {
			serviceCreated := false
			client := newGatewayTestClient(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/system/init":
				case "/session/login":
					http.SetCookie(w, &http.Cookie{Name: "session", Value: "test"})
				case "/v1/service-sources":
					var body map[string]interface{}
					json.NewDecoder(r.Body).Decode(&body)
					if body["type"] != tc.kind || body["port"] != float64(8000) {
						t.Errorf("wrong upstream service source: %#v", body)
					}
					serviceCreated = true
				case "/v1/ai/providers":
					var body map[string]interface{}
					json.NewDecoder(r.Body).Decode(&body)
					raw := body["rawConfigs"].(map[string]interface{})
					if !serviceCreated || raw["openaiCustomServiceName"] != "onboarding-default."+tc.kind || raw["openaiCustomServicePort"] != float64(8000) || raw["openaiCustomUrl"] != "http://"+tc.host+"/v1" {
						t.Errorf("provider not connected to service source: %#v", raw)
					}
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
			})
			c := NewHigressClient(Config{ConsoleURL: "http://higress.test"}, client)
			_, _, err := c.ManageAI(context.Background(), http.MethodPost, "providers", "", json.RawMessage(`{"name":"onboarding-default","type":"openai","tokens":["synthetic-key"],"rawConfigs":{"openaiCustomUrl":"http://`+tc.host+`:8000/v1"}}`))
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestManageProviderRejectsMalformedEndpointBeforeWriting(t *testing.T) {
	c := NewHigressClient(Config{ConsoleURL: "http://higress.test"}, newGatewayTestClient(func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request: %s", r.URL.Path) }))
	for _, endpoint := range []string{"file:///tmp/model", "https://user:password@example.com/v1", "http://[::1]:8000/v1", "http://example.com:70000/v1"} {
		payload, _ := json.Marshal(map[string]interface{}{"name": "onboarding-default", "rawConfigs": map[string]interface{}{"openaiCustomUrl": endpoint}})
		_, _, err := c.ManageAI(context.Background(), http.MethodPost, "providers", "", payload)
		if err == nil || !strings.Contains(err.Error(), "endpoint") && !strings.Contains(err.Error(), "port") {
			t.Errorf("endpoint %s: err=%v", endpoint, err)
		}
	}
}
