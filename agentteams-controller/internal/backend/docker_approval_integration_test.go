package backend

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/credentialapproval"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/grants"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/secureenv"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Keep the Docker network internal. Tunnel only signed check packets through
// stdin/stdout so the controller and its Docker socket stay on the test host.
const approvalRelay = `
from http.server import BaseHTTPRequestHandler, HTTPServer
import sys
class Handler(BaseHTTPRequestHandler):
 def log_message(self,*args):pass
 def do_POST(self):
  assert self.path=="/internal/envproxy/check"
  print(self.headers['X-Envproxy-Check'],self.rfile.read(int(self.headers['Content-Length'])).decode(),flush=True)
  status,body=input().split(' ',1)
  self.send_response(int(status));self.end_headers();self.wfile.write(body.encode())
s=HTTPServer(('',8090),Handler)
print('ready',flush=True)
s.serve_forever()
`

func startFixtureApprovals(t *testing.T, ctx context.Context, net string, d *DockerBackend, w *v1.Worker, values map[string]string) {
	t.Helper()
	scheme := runtime.NewScheme()
	if v1.AddToScheme(scheme) != nil || corev1.AddToScheme(scheme) != nil {
		t.Fatal("scheme")
	}
	data := map[string][]byte{}
	for k, v := range values {
		data[k] = []byte(v)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(w, secureenv.New(w, w.Spec.SecureEnvRevision, data)).Build()
	gate := credentialapproval.New(c, w.Namespace, d, grants.NewFile(t.TempDir()))
	relay := net + "-relay"
	d.config.EnvApprovalURL = "http://" + relay + ":8090"
	proc := exec.CommandContext(ctx, "docker", "run", "--rm", "--name", relay, "--network", net, "-i", "python:3.13-slim-bookworm", "python", "-c", approvalRelay)
	proc.Stderr = os.Stderr
	in, _ := proc.StdinPipe()
	out, _ := proc.StdoutPipe()
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", relay).Run()
		in.Close()
		<-done
		proc.Wait()
	})
	scanner := bufio.NewScanner(out)
	if !scanner.Scan() || scanner.Text() != "ready" {
		close(done)
		t.Fatal("approval fixture unavailable")
	}
	go func() {
		defer close(done)
		for scanner.Scan() {
			sig, body, _ := strings.Cut(scanner.Text(), " ")
			req := httptest.NewRequest("POST", "/internal/envproxy/check", strings.NewReader(body))
			req.Header.Set("X-Envproxy-Check", sig)
			res := httptest.NewRecorder()
			gate.Check(res, req)
			fmt.Fprintf(in, "%d %s\n", res.Code, strings.TrimSpace(res.Body.String()))
		}
	}()
	server := httptest.NewServer(http.HandlerFunc(func(res http.ResponseWriter, r *http.Request) {
		gate.ServeHTTP(res, r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{Role: auth.RoleAdmin, MatrixUserID: "@admin:fixture"})))
	}))
	t.Cleanup(server.Close)
	if driver := os.Getenv("ENVPROXY_CARD_DRIVER"); driver != "" {
		cmd := exec.CommandContext(ctx, driver, server.URL, w.Name)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.Process != nil {
				if t.Failed() {
					cmd.Process.Signal(os.Interrupt)
				}
				if err := cmd.Wait(); err != nil {
					t.Error("card verification", err)
				}
			}
		})
		return
	}
	stop, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	t.Cleanup(func() { cancel(); <-finished })
	go func() {
		defer close(finished)
		seen := 0
		for {
			select {
			case <-stop.Done():
				return
			case <-time.After(40 * time.Millisecond):
			}
			resp, err := http.Get(server.URL)
			if err != nil {
				return
			}
			var pending []struct{ ID, Worker, Host, Field, Path string }
			err = json.NewDecoder(resp.Body).Decode(&pending)
			resp.Body.Close()
			if err != nil {
				t.Error(err)
				return
			}
			for _, p := range pending {
				answer := "always"
				switch p.Host {
				case "once.test":
					seen++
					if seen == 1 {
						answer = "once"
					} else {
						answer = "deny"
					}
				case "wrong.test":
					answer = "once"
				case "api.test", "second.test", "fixture.cn-beijing.maas.aliyuncs.com":
				default:
					t.Error("unexpected host", p.Host)
					answer = "deny"
				}
				resp, err = http.Post(server.URL, "application/json", strings.NewReader(fmt.Sprintf(`{"id":%q,"decision":%q}`, p.ID, answer)))
				if err != nil {
					t.Error(err)
					return
				}
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Error("decision not accepted", resp.StatusCode)
				}
				t.Log("approval receipt", p.Worker, p.Field, p.Host, answer, resp.StatusCode)
			}
		}
	}()
}
