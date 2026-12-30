package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWorkerRuntimeHandoffUsesControllerConditionAndStableRequest(t *testing.T) {
	for _, tc := range []struct{ name, etag, id, flag string }{
		{"new", "", "", "If-None-Match"},
		{"retry", `"existing"`, "request-one", "If-Match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/api/v1/workers/alice/runtime-handoff" || r.Header.Get("Authorization") != "Bearer test" {
					t.Errorf("unexpected route or identity")
				}
				if r.Method == "GET" {
					if tc.etag != "" {
						w.Header().Set("ETag", tc.etag)
						fmt.Fprint(w, `{"handoff":{"id":"request-one","phase":"draining","target_runtime":"hermes"}}`)
					} else {
						fmt.Fprint(w, `{}`)
					}
					return
				}
				condition := tc.etag
				if condition == "" {
					condition = "*"
				}
				if r.Method != "POST" || r.Header.Get(tc.flag) != condition {
					t.Errorf("condition missing %v", r.Header)
				}
				var req struct {
					ID     string `json:"request_id"`
					Target string `json:"target_runtime"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" || req.Target != "hermes" || (tc.id != "" && req.ID != tc.id) {
					t.Errorf("bad request: %+v %v", req, err)
				}
				fmt.Fprint(w, `{"handoff":{"id":"request-one","phase":"draining","target_runtime":"hermes"}}`)
			}))
			defer s.Close()
			t.Setenv("AGENTTEAMS_CONTROLLER_URL", s.URL)
			t.Setenv("AGENTTEAMS_AUTH_TOKEN", "test")
			var out bytes.Buffer
			cmd := workerCmd()
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"switch-runtime", "--name", "alice", "--runtime", "hermes"})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if calls != 2 || !strings.Contains(out.String(), "draining") {
				t.Fatalf("calls=%d, output=%s", calls, out.String())
			}
		})
	}
}

func TestSwitchRuntimeRetriesFailedTargetWithFreshRequest(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		var posted string
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.Header().Set("ETag", `"current"`)
				fmt.Fprint(w, `{"handoff":{"id":"old","phase":"creating","target_runtime":"qwenpaw"},"target_failure":"OOMKilled"}`)
				return
			}
			var req map[string]string
			if r.Header.Get("If-Match") != `"current"` || json.NewDecoder(r.Body).Decode(&req) != nil {
				t.Error("missing conditional replacement")
			}
			posted = req["request_id"]
			fmt.Fprint(w, `{}`)
		}))
		t.Setenv("AGENTTEAMS_CONTROLLER_URL", s.URL)
		cmd := workerCmd()
		args := []string{"switch-runtime", "--name", "alice", "--runtime", "qwenpaw"}
		if explicit {
			args = append(args, "--request-id", "old")
		}
		cmd.SetArgs(args)
		err := cmd.Execute()
		s.Close()
		if err != nil || posted == "" || (posted == "old") != explicit {
			t.Fatalf("explicit=%v request=%q err=%v", explicit, posted, err)
		}
	}
}

func TestSwitchRuntimeCompletedHandoff(t *testing.T) {
	for _, tc := range []struct {
		name, active    string
		explicit, reuse bool
	}{
		{"different Harness", "qwenpaw", false, false},
		{"same Harness after restart", "codex-chatgpt", false, true},
		{"explicit retry after switch", "qwenpaw", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posted map[string]string
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Header().Set("ETag", `"current"`)
					fmt.Fprintf(w, `{"active_start":{"instance_id":"new","runtime":%q},
						"handoff":{"id":"first","phase":"completed","target_runtime":"codex",
						"target_subscription":"chatgpt","nativeModel":"gpt-5","nativeEffort":"low",
						"target":{"instance_id":"old","runtime":"codex-chatgpt"}}}`, tc.active)
					return
				}
				if r.Method != http.MethodPost || r.Header.Get("If-Match") != `"current"` || json.NewDecoder(r.Body).Decode(&posted) != nil {
					t.Error("expected conditional handoff request")
				}
				fmt.Fprint(w, `{}`)
			}))
			defer s.Close()
			t.Setenv("AGENTTEAMS_CONTROLLER_URL", s.URL)
			cmd := workerCmd()
			args := []string{"switch-runtime", "--name", "alice", "--runtime", "codex", "--subscription", "chatgpt"}
			if tc.explicit {
				args = append(args, "--request-id", "first")
			}
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if id := posted["request_id"]; id == "" || (id == "first") != tc.reuse {
				t.Errorf("request_id=%q, want reuse=%v", id, tc.reuse)
			}
			if tc.reuse {
				if posted["nativeModel"] != "gpt-5" || posted["nativeEffort"] != "low" {
					t.Errorf("lost native selection on retry: %v", posted)
				}
			} else if posted["nativeModel"] != "" || posted["nativeEffort"] != "" {
				t.Errorf("inherited stale native selection: %v", posted)
			}
		})
	}
}

func TestSwitchRuntimePreservesSelectionOnRetry(t *testing.T) {
	for _, tc := range []struct {
		name, failure, explicit string
		sameID, keepSelection   bool
	}{
		{"in progress", "", "", true, true},
		{"failed target", "OOMKilled", "", false, true},
		{"explicit replay", "OOMKilled", "old", true, true},
		{"unrelated request", "OOMKilled", "other", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Header().Set("ETag", `"current"`)
					fmt.Fprintf(w, `{"handoff":{"id":"old","phase":"creating","target_runtime":"antigravity","target_subscription":"google-ai","nativeModel":"gemini-helium","nativeEffort":"low"},"target_failure":%q}`, tc.failure)
					return
				}
				var req map[string]string
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req["request_id"] == "" || (req["request_id"] == "old") != tc.sameID {
					t.Errorf("unexpected retry: %v %v", req, err)
				}
				if (req["nativeModel"] == "gemini-helium" && req["nativeEffort"] == "low") != tc.keepSelection {
					t.Errorf("wrong native selection: %v", req)
				}
				fmt.Fprint(w, "{}")
			}))
			defer s.Close()
			t.Setenv("AGENTTEAMS_CONTROLLER_URL", s.URL)
			cmd := workerCmd()
			cmd.SetArgs([]string{"switch-runtime", "--name", "alice", "--runtime", "antigravity", "--subscription", "google-ai", "--request-id", tc.explicit})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWorkerRuntimeStatusOnlyReadsCurrentOperation(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("status mutated state")
		}
		fmt.Fprint(w, `{"handoff":{"id":"saved","phase":"recovering","target_runtime":"qwenpaw"},"target_failure":"Container ran out of memory (OOMKilled)."}`)
	}))
	defer s.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", s.URL)
	for _, format := range [][]string{nil, {"-o", "json"}} {
		var out bytes.Buffer
		cmd := workerCmd()
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"runtime-status", "--name", "alice"}, format...))
		if err := cmd.Execute(); err != nil || !strings.Contains(out.String(), "recovering") || !strings.Contains(out.String(), "OOMKilled") {
			t.Fatalf("out=%s err=%v", out.String(), err)
		}
	}
}
