package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProjectCancelCommandForwardsSubmissionID(t *testing.T) {
	var requestBody map[string]any
	var requestMethod string
	var requestPath string
	var requestTeam string
	var decodeErr error
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestMethod = r.Method
		requestPath = r.URL.Path
		requestTeam = r.URL.Query().Get("team")
		decodeErr = json.NewDecoder(r.Body).Decode(&requestBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "test-token")

	cmd := projectCancelCmd()
	cmd.SetArgs([]string{
		"p1", "t1",
		"--reason", "superseded",
		"--submission-id", "submission-1",
		"--team", "alpha-team",
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if decodeErr != nil {
		t.Fatalf("decode request: %v", decodeErr)
	}
	if requestMethod != http.MethodPost || requestPath != "/api/v1/projects/p1/tasks/t1/cancel" {
		t.Fatalf("request=%s %s", requestMethod, requestPath)
	}
	if requestTeam != "alpha-team" {
		t.Fatalf("team query=%q, want alpha-team", requestTeam)
	}
	if requestBody["submissionId"] != "submission-1" {
		t.Fatalf("request body=%v, want submissionId", requestBody)
	}
}

func TestGetProjectsCommandForwardsIncludeTasks(t *testing.T) {
	requested := make(chan *http.Request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested <- r.Clone(r.Context())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"project_id":"p1","nodes":[],"next":[],"interrupts":[]}`))
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "test-token")

	cmd := getProjectsCmd()
	cmd.SetArgs([]string{"p1", "--include-tasks", "-o", "json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	req := <-requested
	if req.URL.Path != "/api/v1/projects/p1/workflow" || req.URL.Query().Get("includeTasks") != "true" {
		t.Fatalf("request URL=%s, want workflow?includeTasks=true", req.URL.String())
	}
}

func TestGetProjectsCommandIncludeTasksRequiresJSONOutput(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)

	cmd := getProjectsCmd()
	cmd.SetArgs([]string{"p1", "--include-tasks"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--include-tasks requires -o json") {
		t.Fatalf("error=%v, want JSON output requirement", err)
	}
	if requests != 0 {
		t.Fatalf("requests=%d, want no request for invalid flag combination", requests)
	}
}

func runProjectAttentionCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := projectCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestProjectAttentionCommandForwardsFiltersAndPreservesJSON(t *testing.T) {
	var gotMethod, gotPath, gotTeam, gotLimit, gotIncludeResolved string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotTeam = r.URL.Query().Get("team")
		gotLimit = r.URL.Query().Get("limit")
		gotIncludeResolved = r.URL.Query().Get("include_resolved")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"project_id":"demo-project","items":[{"task_id":"t1","kind":"decision","question":"Ship it?","resolved":false,"task_title":"Release gate","options":[{"id":"yes","label":"Yes"}],"future_field":{"x":1}}],"count":1,"next_cursor":"cursor-1"}`))
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "test-token")

	out, err := runProjectAttentionCommand(t, "attention", "demo-project", "--team", "alpha", "--limit", "10", "--include-resolved", "-o", "json")
	if err != nil {
		t.Fatalf("execute: %v (output=%s)", err, out)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/v1/projects/demo-project/attention" {
		t.Fatalf("request=%s %s, want GET /api/v1/projects/demo-project/attention", gotMethod, gotPath)
	}
	if gotTeam != "alpha" || gotLimit != "10" || gotIncludeResolved != "1" {
		t.Fatalf("query team=%q limit=%q include_resolved=%q, want alpha/10/1", gotTeam, gotLimit, gotIncludeResolved)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, out)
	}
	if payload["next_cursor"] != "cursor-1" {
		t.Fatalf("JSON output did not preserve additional response field: %v", payload)
	}
	items, ok := payload["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("JSON items=%v, want one item", payload["items"])
	}
	item := items[0].(map[string]any)
	if item["task_title"] != "Release gate" {
		t.Fatalf("JSON output did not preserve item fields: %v", item)
	}
}

func TestProjectAttentionCommandTableShowsPendingAndResolved(t *testing.T) {
	var gotQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		if r.URL.Path != "/api/v1/projects/demo-project/attention" {
			t.Fatalf("path=%q, want /api/v1/projects/demo-project/attention", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"project_id":"demo-project","items":[{"task_id":"t1","kind":"decision","question":"Ship it?","resolved":false},{"task_id":"t2","kind":"approval","question":"Approve budget?","resolved":true}],"count":2}`))
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "test-token")

	out, err := runProjectAttentionCommand(t, "attention", "demo-project")
	if err != nil {
		t.Fatalf("execute: %v (output=%s)", err, out)
	}
	if gotQuery != "" {
		t.Fatalf("query=%q, want no query for default attention list", gotQuery)
	}
	for _, want := range []string{"TASK ID", "KIND", "STATE", "QUESTION", "t1", "decision", "pending", "Ship it?", "t2", "approval", "resolved", "Approve budget?"} {
		if !strings.Contains(out, want) {
			t.Fatalf("table output missing %q:\n%s", want, out)
		}
	}
}

func TestProjectAttentionCommandValidatesOutputAndLimit(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "test-token")

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "zero limit", args: []string{"attention", "demo-project", "--limit", "0"}, want: "limit must be a positive integer"},
		{name: "bad output", args: []string{"attention", "demo-project", "-o", "yaml"}, want: "output must be table or json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runProjectAttentionCommand(t, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error=%v output=%s, want %q", err, out, tc.want)
			}
		})
	}
	if requests != 0 {
		t.Fatalf("requests=%d, want no HTTP requests for invalid flags", requests)
	}
}
