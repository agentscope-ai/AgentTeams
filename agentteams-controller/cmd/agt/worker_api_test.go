package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTeamyWorkerAPI(t *testing.T) {
	enabled := false
	writes := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/workers/demo/publication" {
			t.Error(r.URL.Path)
		}
		if r.Method == "POST" {
			var body struct {
				Action, Revision string
				DeferKey         bool
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || !body.DeferKey || body.Revision != "current" {
				t.Error("unexpected write")
			}
			enabled = body.Action == "enable"
			writes++
		}
		json.NewEncoder(w).Encode(map[string]any{"domain": "demo.localhost", "enabled": enabled, "apiKey": "do-not-print", "revision": "current"})
	}))
	defer s.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", s.URL)
	for _, action := range []string{"status", "enable", "enable", "disable", "disable"} {
		var out bytes.Buffer
		c := newRootCommand("agt")
		c.SetArgs([]string{"gateway", "worker-api", action, "demo"})
		c.SetOut(&out)
		if err := c.Execute(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "demo.localhost") || strings.Contains(out.String(), "do-not-print") {
			t.Fatal("unsafe or missing output")
		}
	}
	if writes != 2 || enabled {
		t.Fatal("unexpected lifecycle")
	}
}
