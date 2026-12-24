//go:build integration

package integration

import (
	"net/http"
	"net/http/httptest"
	"testing"

	cfgmod "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/config"
)

func newConfigHTTP(t *testing.T) *httptest.Server {
	t.Helper()
	s := newConfigStore(t)
	h := &cfgmod.Handler{Store: s}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/api/v1/config")
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func TestConfigHTTP(t *testing.T) {
	ts := newConfigHTTP(t)

	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/providers", `{"provider_id":"p1","name":"local","kind":"openai","enabled":true}`, nil)
	if code != http.StatusOK || body["version"].(float64) != 1 {
		t.Fatalf("provider v1 = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/providers", `{"provider_id":"p1","name":"local","kind":"openai","enabled":false}`, nil)
	if code != http.StatusOK || body["version"].(float64) != 2 {
		t.Fatalf("provider v2 = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/config/providers", "", nil)
	if code != http.StatusOK {
		t.Fatalf("list providers = %d", code)
	}
	if ps, _ := body["providers"].([]any); len(ps) != 1 {
		t.Fatalf("providers = %v", body["providers"])
	}

	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/routes", `{"route_id":"r1","provider_id":"p1","model":"m1","enabled":true}`, nil)
	if code != http.StatusOK {
		t.Fatalf("route = %d", code)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/config/routes?provider_id=p1", "", nil)
	if code != http.StatusOK {
		t.Fatalf("routes = %d", code)
	}
	if rs, _ := body["routes"].([]any); len(rs) != 1 {
		t.Fatalf("routes = %v", body["routes"])
	}

	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/grants", `{"grant_id":"g1","subject_type":"team","subject_id":"team-a","route_id":"r1","enabled":true}`, nil)
	if code != http.StatusOK {
		t.Fatalf("grant = %d", code)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/config/grants?subject_type=team&subject_id=team-a", "", nil)
	if code != http.StatusOK {
		t.Fatalf("grants = %d", code)
	}
	if gs, _ := body["grants"].([]any); len(gs) != 1 {
		t.Fatalf("grants = %v", body["grants"])
	}

	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/mcp-servers", `{"server_id":"m1","name":"search","endpoint":"http://mcp","enabled":true}`, nil)
	if code != http.StatusOK {
		t.Fatalf("mcp = %d", code)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/config/mcp-servers", "", nil)
	if code != http.StatusOK {
		t.Fatalf("mcp list = %d", code)
	}
	if ms, _ := body["mcp_servers"].([]any); len(ms) != 1 {
		t.Fatalf("mcp servers = %v", body["mcp_servers"])
	}

	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/module-pins", `{"module":"taskforge","version":"1.0.0","channel":"alpha","enabled":true}`, nil)
	if code != http.StatusOK {
		t.Fatalf("pin = %d", code)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/config/module-pins", "", nil)
	if code != http.StatusOK {
		t.Fatalf("pin list = %d", code)
	}
	if ps, _ := body["module_pins"].([]any); len(ps) != 1 {
		t.Fatalf("pins = %v", body["module_pins"])
	}

	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/config/providers", `{bad json`, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("bad body = %d", code)
	}
}
