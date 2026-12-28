package main

import (
	"bytes"
	"encoding/json"
	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGatewayCLIUsesSharedAssetAPIAndWorkerProbe(t *testing.T) {
	paths := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(paths) == 1 && (body["action"] != "save" || body["input"] == nil) {
			t.Error("missing asset input")
		}
		if len(paths) == 2 && (body["kind"] != "mcp" || body["server"] != "docs") {
			t.Error("incorrect Worker probe")
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	file := filepath.Join(t.TempDir(), "mcp.yaml")
	_ = os.WriteFile(file, []byte("name: docs\nconnection:\n  kind: proxy\n"), 0600)
	for _, args := range [][]string{{"gateway", "mcps", "save", "-f", file}, {"gateway", "mcps", "verify", "docs", "--worker", "alice"}} {
		cmd := newRootCommand("agt")
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	}
	if len(paths) != 2 || paths[0] != "/api/v1/gateway/assets/mcps" || paths[1] != "/api/v1/workers/alice/gateway-probe" {
		t.Fatal(paths)
	}
}

func TestSecureInputCLI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var spec map[string]any
		_ = json.NewDecoder(r.Body).Decode(&spec)
		display, _ := spec["display"].(map[string]any)
		if display["title"] != "团队授权" || display["label"] != "访问令牌" {
			t.Error(display)
		}
		if r.URL.Path != "/api/v1/secure-inputs" || spec["recipient"] != "@alice:test" || spec["model"] != "demo" || spec["provider"] != "bailian" || spec["name"] != "demo" {
			t.Error(r.URL.Path, spec)
		}
		_, _ = w.Write([]byte(`{"id":"11111111111111111111111111111111"}`))
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	cmd := newRootCommand("agt")
	var out bytes.Buffer
	cmd.SetOut(&out)
	var hint bytes.Buffer
	cmd.SetErr(&hint)
	cmd.SetArgs([]string{"gateway", "secure-input", "bailian", "demo", "--recipient", "@alice:test", "--model", "demo", "--title", "团队授权", "--label", "访问令牌"})
	if err := cmd.Execute(); err != nil || out.String() != "[secure_input:11111111111111111111111111111111]\n" {
		t.Fatal(err, out.String())
	}
	if !bytes.Contains(hint.Bytes(), []byte("not delivered")) {
		t.Fatal("missing delivery instructions")
	}
}

func TestFailedModelVerificationDoesNotSuggestRetry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":false}`))
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	cmd := newRootCommand("agt")
	cmd.SetArgs([]string{"gateway", "models", "verify", "demo", "--model", "test-model"})
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	err := cmd.Execute()
	if strings.Contains(output.String(), "Usage:") {
		t.Fatal("a failed probe must not be reported as a CLI usage error")
	}
	if err == nil || !strings.Contains(err.Error(), "verification failed") || strings.Contains(err.Error(), "retry") {
		t.Fatalf("expected a terminal verification failure, got %v", err)
	}
}

func TestSecureInputResolvedFieldCLI(t *testing.T) {
	for kind, field := range map[string]string{"agent-env": "DEMO_KEY", "model-key": "apiKey", "mcp-header": "X-Token"} {
		t.Run(kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var spec map[string]any
				if err := json.NewDecoder(r.Body).Decode(&spec); err != nil || spec["field"] != field || spec["name"] != "demo" || spec["provider"] != kind || spec["recipient"] != "@alice:test" || spec["value"] != nil {
					t.Error("incorrect binding")
				}
				_, _ = w.Write([]byte(`{"id":"11111111111111111111111111111111"}`))
			}))
			defer server.Close()
			t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
			cmd := newRootCommand("agt")
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"gateway", "secure-input", kind, "demo", "--field", field, "--recipient", "@alice:test"})
			if err := cmd.Execute(); err != nil || out.String() != "[secure_input:11111111111111111111111111111111]\n" {
				t.Fatal(err, out.String())
			}
		})
	}
}

func TestCreateSubscriptionWorkerCard(t *testing.T) {
	for profile, provider := range map[string]string{"qwenpaw-chatgpt": "qwenpaw-chatgpt-worker", "deepseek-harness-chatgpt": "deepseek-harness-chatgpt-worker", "codex-chatgpt": "chatgpt-worker", "qoder-subscription": "qoder-subscription-worker", "antigravity": "antigravity-worker"} {
		t.Run(profile, func(t *testing.T) {
			runtime, subscription := v1.RuntimeFields(profile)
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if r.Method != "POST" || body["name"] != "alice" {
					t.Error(body)
				}
				if calls == 1 {
					if r.URL.Path != "/api/v1/workers" || body["runtime"] != runtime || body["subscription"] != subscription || body["modelProvider"] != nil || body["recipient"] != nil {
						t.Error(body)
					}
					_, _ = w.Write([]byte("{}"))
					return
				}
				if calls == 2 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if calls != 3 || r.URL.RequestURI() != "/api/v1/secure-inputs?waitForLogin=true" || body["recipient"] != "@admin:test" || body["provider"] != provider {
					t.Error(r.URL, body)
				}
				_, _ = w.Write([]byte(`{"id":"11111111111111111111111111111111","deviceCode":"never echo"}`))
			}))
			defer server.Close()
			t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
			cmd := createWorkerCmd()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"--name", "alice", "--runtime", runtime, "--subscription", subscription, "--authorize-for", "@admin:test"})
			if err := cmd.Execute(); err != nil || out.String() != "[secure_input:11111111111111111111111111111111]\n" {
				t.Fatal(err, out.String())
			}
		})
	}
}
