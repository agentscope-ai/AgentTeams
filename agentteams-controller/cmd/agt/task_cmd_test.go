package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTaskGetUsesPublicResourceAndSingleRequest(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/tasks/t1" || r.URL.Query().Get("team") != "alpha" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing configured identity")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"v1","task":{"id":"t1","status":"submitted","submissionId":"s1"}}`))
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "test-token")
	cmd := newRootCommand("agt")
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetArgs([]string{"task", "get", "t1", "--team", "alpha"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if requests != 1 || !json.Valid(output.Bytes()) {
		t.Fatalf("requests=%d, output=%q", requests, output.String())
	}
}

func TestTaskGetRejectsNonTaskIdentifiersWithoutRequest(t *testing.T) {
	for _, id := range []string{"../t1", "a/b", "t1?team=other", "t1#fragment"} {
		t.Run(id, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
			defer server.Close()
			t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
			cmd := newRootCommand("agt")
			cmd.SetArgs([]string{"task", "get", id})
			if err := cmd.Execute(); err == nil || requests != 0 {
				t.Fatalf("must reject identifier locally; err=%v requests=%d", err, requests)
			}
		})
	}
}

func TestTaskRetryExecution(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var data struct {
			MainTaskID   string
			Generation   uint64
			Instructions string
			Reason       string
		}
		if r.Method != "POST" || r.URL.Path != "/api/v1/tasks/node/retry-execution" || r.URL.Query().Get("team") != "alpha" || r.Header.Get("Authorization") != "Bearer leader" || json.NewDecoder(r.Body).Decode(&data) != nil || data.MainTaskID != "main" || data.Generation != 2 || data.Reason != "stalled" || data.Instructions != "resume from verified inputs" {
			t.Error("invalid retry request")
		}
		w.Write([]byte(`{"replacementTaskId":"new-id","dispatchStatus":"ready"}`))
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "leader")
	for _, gen := range []string{"0", "2"} {
		cmd := newRootCommand("agt")
		cmd.SetArgs([]string{"task", "retry-execution", "node", "--team", "alpha", "--main", "main", "--generation", gen, "--reason", "stalled", "--instructions", "resume from verified inputs"})
		if err := cmd.Execute(); (err == nil) != (gen == "2") {
			t.Fatalf("generation %s: %v", gen, err)
		}
	}
	if requests != 1 {
		t.Fatalf("%d requests", requests)
	}
}
