package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPromptSetDoesNotAcceptCallerSuppliedSource(t *testing.T) {
	const content = "# New instructions\n"
	file := filepath.Join(t.TempDir(), "AGENTS.md")
	if err := os.WriteFile(file, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/api/v1/workers/worker/prompt" {
			t.Errorf("unexpected prompt request: %s %s", r.Method, r.URL.Path)
		}
		var input map[string]string
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input) != 2 || input["content"] != content || input["etag"] != "revision" {
			t.Errorf("invalid write body: %v (%v)", input, err)
		}
		if r.Header.Get("X-AgentTeams-Origin-Event-ID") != "" || r.Header.Get("X-AgentTeams-Source-Event-ID") != "" ||
			r.Header.Get("X-AgentTeams-Prompt-Origin") != "" {
			t.Error("prompt CLI forwarded caller-supplied source metadata")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "fixture")
	t.Setenv("AGENTTEAMS_PROMPT_ORIGIN_SOCKET", "")
	t.Setenv("AGENTTEAMS_ORIGIN_EVENT_ID", "$caller-supplied")
	t.Setenv("AGENTTEAMS_SOURCE_EVENT_ID", "$caller-supplied")
	args := []string{"set", "--worker", "worker", "--file", file, "--etag", "revision"}
	cmd := promptCmd()
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--source-event-id", "--matrix-approval-event"} {
		cmd := promptCmd()
		cmd.SetArgs(append(args, flag, "$caller-supplied"))
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "unknown flag: "+flag) {
			t.Fatalf("%s was not rejected as an unknown flag: %v", flag, err)
		}
	}
}
