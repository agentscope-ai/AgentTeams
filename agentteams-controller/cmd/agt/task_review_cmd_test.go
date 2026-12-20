package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTaskReviewCommandsSendOneExactCandidateDecision(t *testing.T) {
	for _, action := range []string{"accept", "reject"} {
		t.Run(action, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var input map[string]string
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/tasks/t1/"+action || r.URL.Query().Get("team") != "alpha" || json.NewDecoder(r.Body).Decode(&input) != nil || len(input) != 2 || input["submissionId"] != "candidate-1" || input["note"] != "Independent business evidence" {
					t.Errorf("unexpected review request: %s %s %+v", r.Method, r.URL, input)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"review":{"id":"review-1","submissionId":"candidate-1"},"mainProjection":"pending"}`))
			}))
			defer server.Close()
			t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
			t.Setenv("AGENTTEAMS_AUTH_TOKEN", "fixture")
			cmd := newRootCommand("agt")
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetArgs([]string{"task", action, "t1", "--submission", "candidate-1", "--note", "Independent business evidence", "--team", "alpha"})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			var result struct {
				MainProjection string `json:"mainProjection"`
			}
			if json.Unmarshal(output.Bytes(), &result) != nil || result.MainProjection != "pending" || calls != 1 {
				t.Fatalf("receipt lost: %d %s", calls, output.String())
			}
		})
	}
}

func TestTaskReviewCommandsRejectIncompleteDecisionsBeforeNetwork(t *testing.T) {
	for _, args := range [][]string{
		{"task", "accept", "t1", "--note", "Evidence"},
		{"task", "reject", "t1", "--submission", "candidate"},
		{"task", "accept", "../t1", "--submission", "candidate", "--note", "Evidence"},
		{"task", "accept", "t1", "--submission", "candidate", "--note", "   "},
	} {
		cmd := newRootCommand("agt")
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); err == nil {
			t.Fatalf("invalid decision accepted: %v", args)
		}
	}
}

func TestTaskRejectCommandIncludesExplicitReplacementSpec(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input map[string]string
		if json.NewDecoder(r.Body).Decode(&input) != nil || r.URL.Path != "/api/v1/tasks/t1/reject" || input["replacementSpec"] != "Fix exact cents" {
			t.Errorf("wrong replacement request: %+v", input)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"replacementTaskId":"exec-new"}`))
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "fixture")
	cmd := newRootCommand("agt")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"task", "reject", "t1", "--submission", "s1", "--note", "QA failed", "--replacement-spec", "Fix exact cents"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out.Bytes(), []byte("exec-new")) {
		t.Fatal("replacement receipt lost")
	}
}

func TestTaskRejectCommandSendsCorrectionGraph(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ReplacementNodes []struct {
				ID         string   `json:"id"`
				AssignedTo string   `json:"assignedTo"`
				DependsOn  []string `json:"dependsOn"`
			} `json:"replacementNodes"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.ReplacementNodes) != 2 || body.ReplacementNodes[1].DependsOn[0] != "fix" || body.ReplacementNodes[0].AssignedTo != "developer" {
			t.Errorf("correction graph lost: %+v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"replacementTaskId":"exec-fix"}`))
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "fixture")
	cmd := newRootCommand("agt")
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"task", "reject", "t1", "--submission", "s1", "--note", "Failed review", "--replacement-spec", "Fix then recheck", "--replacement-nodes", `[{"id":"fix","assignedTo":"developer","spec":"Fix","dependsOn":[]},{"id":"review","assignedTo":"reviewer","spec":"Recheck","dependsOn":["fix"]}]`})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
}

func TestTaskReviewInterventionsSendExactIdentities(t *testing.T) {
	for _, action := range []string{"recover-review", "approve"} {
		t.Run(action, func(t *testing.T) {
			args := []string{"task", action, "t1", "--team", "alpha", "--submission", "candidate-1"}
			wantEvent := ""
			if action == "recover-review" {
				wantEvent = "failed-1"
				args = append(args, "--event", wantEvent)
			}
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var body map[string]string
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/tasks/t1/"+action || r.URL.Query().Get("team") != "alpha" ||
					json.NewDecoder(r.Body).Decode(&body) != nil || body["submissionId"] != "candidate-1" || body["eventId"] != wantEvent ||
					(action == "approve" && len(body) != 1) {
					t.Errorf("unexpected request %s %s %+v", r.Method, r.URL, body)
				}
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(`{"notification":{"status":"queued","eventId":"new-1"}}`))
			}))
			defer server.Close()
			t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
			t.Setenv("AGENTTEAMS_AUTH_TOKEN", "fixture")
			run := func(args []string) error {
				cmd := newRootCommand("agt")
				cmd.SetOut(&bytes.Buffer{})
				cmd.SetErr(&bytes.Buffer{})
				cmd.SetArgs(args)
				return cmd.Execute()
			}
			if err := run(args[:len(args)-2]); err == nil || calls != 0 {
				t.Fatal("missing identity sent to controller")
			}
			if err := run(args); err != nil || calls != 1 {
				t.Fatalf("expected one intervention, calls=%d err=%v", calls, err)
			}
		})
	}
}
