package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestValidateModelBinding(t *testing.T) {
	c := newModelBindingTestGateway(t, nil)
	for _, tc := range []struct {
		model, provider, conflict string
	}{
		{"team-chat", "qwen", "orphaned"},
		{"solo-chat", "qwen", ""},
		{"solo-chat", "default", "qwen-route"},
		{"fallback-model", "default", ""},
		{"missing-model", "qwen", "default-ai-route"},
	} {
		t.Run(tc.model+"/"+tc.provider, func(t *testing.T) {
			err := c.ValidateModelBinding(t.Context(), tc.provider, tc.model)
			var conflict *ModelBindingConflict
			if tc.conflict == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if !errors.As(err, &conflict) || !strings.Contains(err.Error(), tc.conflict) {
				t.Fatalf("expected conflict mentioning %s, got %v", tc.conflict, err)
			}
		})
	}
}

func TestManageRouteRejectsNewModelOverlap(t *testing.T) {
	for _, tc := range []struct {
		name, method, target, body string
		conflict                   bool
	}{
		{"new duplicate", "POST", "", `{"name":"new","modelPredicates":[{"matchType":"EQUAL","matchValue":"solo-chat"}]}`, true},
		{"new prefix", "POST", "", `{"name":"new","modelPredicates":[{"matchType":"PRE","matchValue":"solo-"}]}`, true},
		{"different domains", "POST", "", `{"name":"new","domains":["other.example"],"modelPredicates":[{"matchType":"EQUAL","matchValue":"solo-chat"}]}`, false},
		{"new unique alias on old conflicted route", "PUT", "qwen-route", `{"modelPredicates":[{"matchType":"EQUAL","matchValue":"team-chat"},{"matchType":"EQUAL","matchValue":"solo-chat"},{"matchType":"EQUAL","matchValue":"new-chat"}]}`, false},
		{"repair old conflict", "PUT", "qwen-route", `{"modelPredicates":[{"matchType":"EQUAL","matchValue":"solo-chat"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			c := newModelBindingTestGateway(t, func() { writes++ })
			_, _, err := c.ManageAI(t.Context(), tc.method, "routes", tc.target, json.RawMessage(tc.body))
			var conflict *ModelBindingConflict
			if tc.conflict {
				if !errors.As(err, &conflict) || writes != 0 {
					t.Fatalf("expected conflict before write, writes=%d, err=%v", writes, err)
				}
			} else if err != nil || writes != 1 {
				t.Fatalf("expected one write, writes=%d, err=%v", writes, err)
			}
		})
	}
}

func newModelBindingTestGateway(t *testing.T, wrote func()) *HigressClient {
	t.Helper()
	routes := map[string]string{
		"qwen-route":       `{"pathPredicate":{"matchType":"PRE","matchValue":"/v1"},"upstreams":[{"provider":"qwen"}],"modelPredicates":[{"matchType":"EQUAL","matchValue":"team-chat"},{"matchType":"EQUAL","matchValue":"solo-chat"}]}`,
		"orphaned":         `{"upstreams":[{"provider":"deleted"}],"modelPredicates":[{"matchType":"EQUAL","matchValue":"team-chat"}]}`,
		"default-ai-route": `{"upstreams":[{"provider":"default"}]}`,
		"other-domain":     `{"domains":["other.example"],"modelPredicates":[{"matchType":"EQUAL","matchValue":"solo-chat"}]}`,
		"other-path":       `{"pathPredicate":{"matchType":"PRE","matchValue":"/not-v1"},"modelPredicates":[{"matchType":"EQUAL","matchValue":"solo-chat"}]}`,
	}
	client := newGatewayTestClient(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/system/init", r.URL.Path == "/session/login":
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "test"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/ai/providers/"):
			_, _ = w.Write([]byte(`{"data":{}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/ai/routes":
			items := make([]map[string]string, 0, len(routes))
			for name := range routes {
				items = append(items, map[string]string{"name": name})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": items})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/ai/routes/"):
			_, _ = w.Write([]byte(`{"data":` + routes[strings.TrimPrefix(r.URL.Path, "/v1/ai/routes/")] + `}`))
		case wrote != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut):
			wrote()
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	return NewHigressClient(Config{ConsoleURL: "http://higress.test", DataPlaneURL: "http://aigw.test:8080"}, client)
}
