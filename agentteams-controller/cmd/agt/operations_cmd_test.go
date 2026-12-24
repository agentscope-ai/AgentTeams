package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOperationsCLI(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"version": "1.2.8", "module": "task", "operations": []map[string]any{{"name": "task.create", "method": "POST", "path": "/api/v1/tasks"}}})
	}))
	defer srv.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", srv.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "tok")
	cmd := operationsCmd()
	cmd.SetArgs([]string{"list"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if gotPath != "/api/v1/operations" {
		t.Fatalf("path = %q", gotPath)
	}
}
