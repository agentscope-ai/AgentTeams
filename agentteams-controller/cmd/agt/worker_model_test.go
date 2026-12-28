package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestManagerCreatesWorkerWithModelConnection(t *testing.T) {
	const single = `[{"name":"remote","rawConfigs":{"modelMapping":{"chat":"upstream"}}},{"name":"local","rawConfigs":{}}]`
	const two = `[{"name":"remote","rawConfigs":{"modelMapping":{"chat":"a"}}},{"name":"other","rawConfigs":{"modelMapping":{"chat":"b"}}}]`
	const routes = `{"routes":[{"name":"remote-route","upstreams":[{"provider":"remote"}]},{"name":"other-route","upstreams":[{"provider":"other"}]},{"name":"default-ai-route","upstreams":[{"provider":"local"}]}]}`
	for _, tc := range []struct {
		name, catalog, routes, model, provider, want string
		apply, blocked                               bool
	}{
		{"default alias", single, routes, "", "", "remote", false, false},
		{"new YAML worker", single, routes, "chat", "", "remote", true, false},
		{"default route", single, routes, "native", "", "", false, false},
		{"ambiguous", two, routes, "chat", "", "", false, true},
		{"explicit", two, routes, "chat", "other", "other", false, false},
		{"unknown provider", single, routes, "chat", "missing", "", false, true},
		{"missing route", single, `{"routes":[]}`, "chat", "", "", false, true},
		{"missing default route", single, `{"routes":[]}`, "native", "", "", false, true},
		{"catalog outage", "", "", "chat", "", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/gateway/assets/models":
					if tc.catalog == "" {
						w.WriteHeader(502)
						return
					}
					fmt.Fprint(w, tc.catalog)
				case "/api/v1/gateway/ai-routes":
					fmt.Fprint(w, tc.routes)
				case "/api/v1/workers/alpha":
					w.WriteHeader(404)
				case "/api/v1/workers":
					if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
						t.Error(err)
					}
					fmt.Fprint(w, `{"name":"alpha"}`)
				default:
					t.Error(r.URL.Path)
					w.WriteHeader(400)
				}
			}))
			defer srv.Close()
			t.Setenv("AGENTTEAMS_CONTROLLER_URL", srv.URL)
			t.Setenv("AGENTTEAMS_AGENT_ROLE", "manager")
			t.Setenv("AGENTTEAMS_DEFAULT_MODEL", "chat")
			var err error
			if tc.apply {
				err = applyOneResource(NewAPIClient(), yamlResource{Kind: "Worker", Metadata: yamlMetadata{Name: "alpha"}, Spec: map[string]any{"model": tc.model, "approvalMode": "allow"}})
			} else {
				cmd := createWorkerCmd()
				args := []string{"--name", "alpha", "--no-wait", "--model", tc.model}
				if tc.provider != "" {
					args = append(args, "--model-provider", tc.provider)
				}
				cmd.SetArgs(args)
				err = cmd.Execute()
			}
			if tc.blocked {
				if err == nil || got != nil {
					t.Fatalf("should block before create: %v %v", got, err)
				}
				return
			}
			p, _ := got["modelProvider"].(string)
			if err != nil || got["name"] != "alpha" || p != tc.want || tc.apply && got["approvalMode"] != "allow" {
				t.Fatalf("create %v, err %v", got, err)
			}
		})
	}
}

func TestGatewayWorkerModelVerifyWaitsForOwnReport(t *testing.T) {
	for _, status := range []string{"ok", "failed", "unknown", "expired"} {
		t.Run(status, func(t *testing.T) {
			reads := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/workers/alpha/gateway-probe":
					expiry := time.Now().Add(time.Minute)
					if status == "expired" {
						expiry = time.Now().Add(-time.Minute)
					}
					fmt.Fprintf(w, `{"queued":true,"status":"pending","request_id":"this","expires_at":%q}`, expiry.Format(time.RFC3339Nano))
				case "/api/v1/workers/alpha/health":
					reads++
					if reads == 1 && status == "failed" {
						fmt.Fprint(w, `{"request_id":"old","status":"ok","reason":"ok"}`)
						return
					}
					fmt.Fprintf(w, `{"request_id":"this","status":%q,"reason":"%s"}`, status, map[string]string{"ok": "ok", "failed": "authentication", "unknown": "unsupported"}[status])
				default:
					t.Error(r.URL.Path)
					w.WriteHeader(400)
				}
			}))
			defer srv.Close()
			t.Setenv("AGENTTEAMS_CONTROLLER_URL", srv.URL)
			cmd := gatewayCmd()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"models", "verify", "--worker", "alpha"})
			err := cmd.Execute()
			if (err == nil) != (status == "ok") || status != "expired" && !strings.Contains(out.String(), `"status": "`+status+`"`) || status == "failed" && reads != 2 {
				t.Fatalf("status=%s reads=%d err=%v output=%s", status, reads, err, out.String())
			}
		})
	}
}

func TestManagerModelSwitchPreflight(t *testing.T) {
	for _, mode := range []string{"bind", "update", "apply", "zip"} {
		for _, ok := range []bool{false, true} {
			t.Run(fmt.Sprint(mode, ok), func(t *testing.T) {
				var checked, written bool
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var b map[string]any
					if r.Method != "GET" {
						_ = json.NewDecoder(r.Body).Decode(&b)
					}
					switch {
					case r.Method == "GET" && r.URL.Path == "/api/v1/workers/alpha":
						fmt.Fprint(w, `{"name":"alpha","model":"old","modelProvider":"before"}`)
					case r.URL.Path == "/api/v1/packages":
						if !ok || !checked {
							t.Error("package uploaded before successful verification")
						}
						fmt.Fprint(w, `{"packageUri":"oss://test"}`)
					case r.URL.Path == "/api/v1/gateway/ai-routes":
						fmt.Fprint(w, `{"routes":[{"name":"new","upstreams":[{"provider":"remote"}]}]}`)
					case b["action"] == "list":
						fmt.Fprint(w, `[{"name":"remote","rawConfigs":{"modelMapping":{"new":"real"}}}]`)
					case b["action"] == "verify":
						checked = b["model"] == "new" && b["name"] == "remote"
						fmt.Fprintf(w, `{"scope":"saved_connection","model":"real","success":%t}`, ok)
					case b["action"] == "bind" || r.Method == "PUT":
						if !checked || !ok || b["model"] != "new" || (b["provider"] != "remote" && b["modelProvider"] != "remote") {
							t.Error("unexpected write", b)
						}
						written = true
						fmt.Fprint(w, `{"success":true}`)
					default:
						t.Error(r.Method, r.URL.Path)
						w.WriteHeader(400)
					}
				}))
				defer srv.Close()
				t.Setenv("AGENTTEAMS_CONTROLLER_URL", srv.URL)
				t.Setenv("AGENTTEAMS_AGENT_ROLE", "manager")
				var err error
				switch mode {
				case "update":
					cmd := updateWorkerCmd()
					cmd.SetArgs([]string{"--name", "alpha", "--model", "new"})
					err = cmd.Execute()
				case "zip":
					path := filepath.Join(t.TempDir(), "worker.zip")
					if err := os.WriteFile(path, buildZip(t, map[string]string{"manifest.json": `{"worker":{"model":"new"}}`}), 0600); err != nil {
						t.Fatal(err)
					}
					err = applyWorkerZip("alpha", path, "", "")
				case "apply":
					err = applyOneResource(NewAPIClient(), yamlResource{Kind: "Worker", Metadata: yamlMetadata{Name: "alpha"}, Spec: map[string]any{"model": "new"}})
				case "bind":
					cmd := gatewayCmd()
					cmd.SetArgs([]string{"models", "bind", "--worker", "alpha", "--provider", "remote", "--model", "new"})
					err = cmd.Execute()
				}
				if !checked || written != ok || (err == nil) != ok {
					t.Fatalf("checked=%v written=%v err=%v", checked, written, err)
				}
			})
		}
	}
}

func TestManagerCreatesNativeWorkerWithoutGatewayOrReadyPoll(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/workers" || r.Method != "POST" {
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(400)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["model"] != "" || body["modelProvider"] != nil {
			t.Error("unexpected model binding")
		}
		fmt.Fprint(w, `{"name":"alpha","phase":"Pending","runtime":"antigravity","subscription":"google-ai"}`)
	}))
	defer srv.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", srv.URL)
	t.Setenv("AGENTTEAMS_AGENT_ROLE", "manager")
	t.Setenv("AGENTTEAMS_DEFAULT_MODEL", "gateway-only")
	t.Setenv("AGENTTEAMS_DEFAULT_WORKER_RUNTIME", "antigravity")
	for _, args := range [][]string{{"--name", "alpha", "--runtime", "antigravity", "--subscription", "google-ai"}, {"--name", "alpha"}} {
		cmd := createWorkerCmd()
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestChatGPTPrivateCatalogCLI(t *testing.T) {
	t.Setenv("AGENTTEAMS_AGENT_ROLE", "manager")
	for _, role := range []string{"worker", "manager"} {
		t.Run(role, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/api/v1/native-models/chatgpt-"+role+"/same" {
					t.Errorf("unexpected account request %s %s", r.Method, r.URL.Path)
				}
				fmt.Fprint(w, `[{"id":"gpt-6.3-astra","name":"Astra","efforts":["high","persistent"]}]`)
			}))
			defer server.Close()
			t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
			cmd := gatewayCmd()
			cmd.SetArgs([]string{"native-models", "chatgpt-" + role, "same"})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNativeMemberCLISelection(t *testing.T) {
	t.Run("ChatGPT", func(t *testing.T) { checkMemberCLISelection(t, "codex", "chatgpt", "gpt-6.3-astra") })
	t.Run("Google", func(t *testing.T) { checkMemberCLISelection(t, "antigravity", "google-ai", "gemini-helium") })
}

func checkMemberCLISelection(t *testing.T, runtime, subscription, model string) {
	t.Setenv("AGENTTEAMS_AGENT_ROLE", "manager")
	for _, role := range []string{"manager", "worker"} {
		for _, op := range []string{"create", "update"} {
			t.Run(op+"-"+role, func(t *testing.T) {
				var body map[string]any
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					path := "/api/v1/" + role + "s"
					if op == "update" {
						path += "/dev"
					}
					if r.URL.Path != path {
						t.Errorf("unexpected gateway request %q", r.URL.Path)
						w.WriteHeader(400)
						return
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					fmt.Fprintf(w, `{"runtime":%q,"name":"dev"}`, runtime)
				}))
				defer server.Close()
				t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
				cmd := createCmd()
				args := []string{role, "--name", "dev"}
				if op == "create" {
					args = append(args, "--runtime", runtime, "--subscription", subscription, "--native-model="+model, "--native-effort=low")
				} else {
					cmd = updateCmd()
					args = append(args, "--native-effort=")
				}
				cmd.SetArgs(args)
				if err := cmd.Execute(); err != nil {
					t.Fatal(err)
				}
				if op == "create" && (body["runtime"] != runtime || body["subscription"] != subscription || body["nativeModel"] != model || body["nativeEffort"] != "low" || body["model"] != "") {
					t.Fatal(body)
				}
				if op == "update" && (len(body) != 1 || body["nativeEffort"] != "") {
					t.Fatal(body)
				}
			})
		}
	}
}
