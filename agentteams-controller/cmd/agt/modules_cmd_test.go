package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestModulesCLIRequests(t *testing.T) {
	var mu sync.Mutex
	type req struct{ method, path, query, body string }
	var got []req
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, req{r.Method, r.URL.Path, r.URL.RawQuery, string(raw)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"module": "taskforge", "version": "1.0.0", "activated": true, "current": "1.0.0"})
	}))
	defer srv.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", srv.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "tok")
	run := func(args ...string) {
		cmd := modulesCmd()
		cmd.SetArgs(args)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	run("update", "--bundle-dir", "/tmp/b", "--manifest-path", "/tmp/m")
	run("list")
	run("rollback")
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("requests = %+v", got)
	}
	if got[0].method != http.MethodPost || got[0].path != "/api/v1/runner-modules/taskforge/update" || !strings.Contains(got[0].body, "bundle_dir") {
		t.Fatalf("update = %+v", got[0])
	}
	if got[1].method != http.MethodGet || got[1].path != "/api/v1/runner-modules/taskforge/modules" || !strings.Contains(got[1].query, "module=taskforge") {
		t.Fatalf("list = %+v", got[1])
	}
	if got[2].method != http.MethodPost || got[2].path != "/api/v1/runner-modules/taskforge/rollback" || !strings.Contains(got[2].body, "taskforge") {
		t.Fatalf("rollback = %+v", got[2])
	}
}
