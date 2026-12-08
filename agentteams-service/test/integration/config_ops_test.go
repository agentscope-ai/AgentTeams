//go:build integration

package integration

import (
	"net/http"
	"testing"
)

func TestConfigOpsHTTP(t *testing.T) {
	ts := newConfigHTTP(t)

	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/runtime/surfaces", `{"runtime":"openclaw","name":"default","definition":{"a":1}}`, nil)
	if code != http.StatusOK || body["version"].(float64) != 1 {
		t.Fatalf("surface v1 = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/runtime/surfaces", `{"runtime":"openclaw","name":"default","definition":{"a":2}}`, nil)
	if code != http.StatusOK || body["version"].(float64) != 2 {
		t.Fatalf("surface v2 = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/config/runtime/surfaces?runtime=openclaw", "", nil)
	if code != http.StatusOK {
		t.Fatalf("surfaces = %d", code)
	}
	if ss, _ := body["surfaces"].([]any); len(ss) != 1 {
		t.Fatalf("surfaces = %v", body["surfaces"])
	}

	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/runtime/defaults", `{"name":"default_model","value":"qwen"}`, nil)
	if code != http.StatusOK {
		t.Fatalf("default = %d", code)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/config/runtime/defaults", "", nil)
	if code != http.StatusOK {
		t.Fatalf("defaults = %d", code)
	}
	if ds, _ := body["defaults"].([]any); len(ds) != 1 {
		t.Fatalf("defaults = %v", body["defaults"])
	}

	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/policies", `{"policy_id":"p1","kind":"quota","scope":"team","definition":{"max":3}}`, nil)
	if code != http.StatusOK {
		t.Fatalf("policy = %d", code)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/config/policies?kind=quota", "", nil)
	if code != http.StatusOK {
		t.Fatalf("policies = %d", code)
	}
	if ps, _ := body["policies"].([]any); len(ps) != 1 {
		t.Fatalf("policies = %v", body["policies"])
	}

	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/channels", `{"channel_id":"c1","kind":"matrix","name":"main","enabled":true,"definition":{"room":"!x"}}`, nil)
	if code != http.StatusOK {
		t.Fatalf("channel = %d", code)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/config/channels?kind=matrix", "", nil)
	if code != http.StatusOK {
		t.Fatalf("channels = %d", code)
	}
	if cs, _ := body["channels"].([]any); len(cs) != 1 {
		t.Fatalf("channels = %v", body["channels"])
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/features", `{"name":"new_ui","enabled":true,"value":{"pct":10}}`, nil)
	if code != http.StatusOK || body["version"].(float64) != 1 {
		t.Fatalf("feature v1 = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/features", `{"name":"new_ui","enabled":false}`, nil)
	if code != http.StatusOK || body["version"].(float64) != 2 {
		t.Fatalf("feature v2 = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/config/features", "", nil)
	if code != http.StatusOK {
		t.Fatalf("features = %d", code)
	}
	if fs, _ := body["features"].([]any); len(fs) != 1 {
		t.Fatalf("features = %v", body["features"])
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/features", `{}`, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("invalid feature = %d", code)
	}
}
