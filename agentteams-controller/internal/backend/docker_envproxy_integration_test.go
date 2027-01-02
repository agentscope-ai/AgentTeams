package backend

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"k8s.io/apimachinery/pkg/types"
)

// Run via tests/envproxy/run.sh. The internal network has no external
// route. Run the original scripts in each Harness filesystem without a model
// account, Matrix or any real vendor credentials.
func TestDockerEnvProxyImages(t *testing.T) {
	dir := os.Getenv("ENVPROXY_FIXTURES")
	if dir == "" {
		t.Skip("requires isolated Docker fixtures")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	docker := func(t *testing.T, input string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %s (%v)", args[0], out, err)
		}
		return strings.TrimSpace(string(out))
	}
	socket := strings.TrimPrefix(docker(t, "", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"), "unix://")
	if !strings.HasPrefix(socket, "/") {
		t.Fatal("requires local Unix Docker socket")
	}
	net := "at-envtest-" + strings.ToLower(rand.Text()[:10])
	// Use an isolated benchmarking subnet so the public-address check
	// remains active. No test exception in the proxy and no Internet route.
	var octet [1]byte
	rand.Read(octet[:])
	docker(t, "", "network", "create", "--internal", "--subnet", fmt.Sprintf("198.19.%d.0/24", octet[0]), net)
	t.Cleanup(func() { docker(t, "", "network", "rm", net) })
	up := docker(t, "", "run", "-d", "--rm", "--network", net, "--network-alias", "api.test",
		"--network-alias", "once.test", "--network-alias", "wrong.test", "--network-alias", "second.test", "--network-alias", "fixture.cn-beijing.maas.aliyuncs.com",
		"-v", dir+"/key.pem:/key.pem:ro", "-v", dir+"/build/mock.pem:/mock.pem:ro", "python:3.13-slim-bookworm", "python", "-c", mockProvider)
	t.Cleanup(func() { docker(t, "", "rm", "-f", up) })
	proxy := docker(t, "", "image", "inspect", "--format", "{{.Id}}", os.Getenv("ENVPROXY_IMAGE"))
	const endpoint = "https://fixture.cn-beijing.maas.aliyuncs.com/api/v1"
	for _, runtime := range []string{RuntimeCodex, RuntimeQwenPaw, RuntimeHermes, RuntimeDeepSeekHarness, RuntimeClaudeCode, RuntimeQoderSubscription, RuntimeAntigravity} {
		t.Run(runtime, func(t *testing.T) {
			name := strings.TrimSuffix(strings.TrimSuffix(runtime, "-subscription"), "-harness")
			base := os.Getenv("ENVPROXY_HARNESS_PREFIX") + name + ":" + os.Getenv("ENVPROXY_VERSION")
			if name == "codex" && os.Getenv("ENVPROXY_CODEX_IMAGE") != "" {
				base = os.Getenv("ENVPROXY_CODEX_IMAGE")
			}
			if runtime == RuntimeAntigravity && os.Getenv("ENVPROXY_ANTIGRAVITY_IMAGE") != "" {
				base = os.Getenv("ENVPROXY_ANTIGRAVITY_IMAGE")
			}
			tag := net + "-" + name + ":local-" + time.Now().Format("20060102150405")
			docker(t, "FROM "+base+"\nENTRYPOINT [\"sleep\",\"480\"]\n", "build", "-q", "-t", tag, "-")
			t.Cleanup(func() { docker(t, "", "image", "rm", tag) })
			d := NewDockerBackend(DockerConfig{DefaultNetwork: net, SocketPath: socket, QoderSubscriptionImage: tag, AntigravityImage: tag}, net+"-")
			d.config.EnvProxyImageID = proxy
			worker := &v1.Worker{}
			worker.UID = types.UID(net + "-" + name)
			worker.Name = name
			worker.Spec.SecureEnvRevision = "0123456789abcdef0123456789abcdef"
			sourceTag := net + "-source:local-" + time.Now().Format("20060102150405")
			if runtime == RuntimeAntigravity {
				source := os.Getenv("ENVPROXY_CODEX_IMAGE")
				if source == "" {
					source = os.Getenv("ENVPROXY_HARNESS_PREFIX") + "codex:" + os.Getenv("ENVPROXY_VERSION")
				}
				docker(t, "FROM "+source+"\nENTRYPOINT [\"sleep\",\"480\"]\n", "build", "-q", "-t", sourceTag, "-")
				t.Cleanup(func() { docker(t, "", "image", "rm", sourceTag) })
			}
			if IsSubscription(runtime) {
				t.Cleanup(func() { docker(t, "", "volume", "rm", nativeVolume(runtime, string(worker.UID))) })
			}
			t.Cleanup(func() {
				if err := d.Delete(ctx, name); err != nil {
					t.Error(err)
				}
				if runtime == RuntimeAntigravity {
					if err := d.deleteDockerVolume(ctx, nativeVolume(runtime, string(worker.UID))+"-volume"); err != nil {
						t.Error(err)
					}
				}
				if s, err := d.WithPrefix("").Status(ctx, envProxyName(net+"-"+name)); err != nil || s.Status != StatusNotFound {
					t.Error("sidecar cleanup failed", err)
				}
			})
			labels := map[string]string{}
			if runtime == RuntimeAntigravity {
				labels[v1.LabelWorker] = name
			}
			req := CreateRequest{
				Name: name, Image: tag, Runtime: runtime, Owner: worker, Labels: labels,
				Env: map[string]string{"AGENTTEAMS_WORKER_NAME": name},
				PrivateEnv: map[string]string{
					"HAPPYSHRIMP_BASE_URL": endpoint, "HAPPYWAN_BASE_URL": endpoint,
					"HAPPYSHRIMP_API_KEY": "fixture-private-value", "HAPPYWAN_API_KEY": "fixture-private-value",
					"WAN_IMAGE_API_KEY": "fixture-private-value", "CUSTOM_API_KEY": "fixture-private-value",
				},
			}
			startFixtureApprovals(t, ctx, net, d, worker, req.PrivateEnv)
			checks := negativeChecks
			var previousID, previousToken string
			if runtime == RuntimeAntigravity {
				if d.HandoffTargetImage(runtime) != tag {
					t.Fatal("target image unavailable")
				}
				from, err := d.Create(ctx, CreateRequest{
					Name: name, Image: sourceTag, Runtime: RuntimeCodex, Owner: worker,
					Env: map[string]string{"AGENTTEAMS_WORKER_NAME": name}, PrivateEnv: req.PrivateEnv,
				})
				if err != nil {
					t.Fatal(err)
				}
				previousID = from.EnvProxyID
				previousToken = docker(t, "", "exec", from.ContainerID, "printenv", "CUSTOM_API_KEY")
				if !strings.HasPrefix(previousToken, "atp_") {
					t.Fatal("source did not receive an opaque handle")
				}
				checks = strings.Replace(checks, "another-worker", previousToken, 1)
				docker(t, "", "cp", dir+"/music.py", from.ContainerID+":/tmp/")
				docker(t, "", "cp", "../../../tests/envproxy/native.py", from.ContainerID+":/tmp/")
				start := strings.Count(docker(t, "", "logs", up), "accepted")
				docker(t, "", "exec", "-w", "/tmp", from.ContainerID, "timeout", "45", "python3", "native.py", "codex", "handoff")
				if strings.Count(docker(t, "", "logs", up), "accepted") != start+2 {
					t.Fatal("source native tool did not authenticate")
				}
				s, err := d.Status(ctx, name)
				if err != nil || s.InstanceID == "" {
					t.Fatal("missing source identity", err)
				}
				for _, step := range []func(context.Context, string, string) (bool, error){d.StopRuntimeInstance, d.RemoveStoppedRuntime} {
					for {
						done, err := step(ctx, name, s.InstanceID)
						if err != nil {
							t.Fatal(err)
						}
						if done {
							break
						}
						time.Sleep(100 * time.Millisecond)
					}
				}
				if status, err := d.WithPrefix("").Status(ctx, envProxyName(net+"-"+name)); err != nil || status.Status != StatusNotFound {
					t.Fatal("source proxy still present", err)
				}
				req.Labels[RuntimeHandoffLabel] = "fixture"
			}
			result, err := d.Create(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			id := result.ContainerID
			if result.EnvProxyID == "" {
				t.Fatal("no proxy")
			}
			if s, err := d.Status(ctx, name); err != nil || s.EnvProxyID != result.EnvProxyID {
				t.Fatal("missing sidecar identity", err)
			}
			if runtime == RuntimeCodex {
				if err := d.Stop(ctx, name); err != nil {
					t.Fatal(err)
				}
				if err := d.Start(ctx, name); err != nil {
					t.Fatal(err)
				}
			}
			for _, s := range []string{docker(t, "", "inspect", id, result.EnvProxyID), docker(t, "", "exec", id, "cat", "/proc/1/environ")} {
				if strings.Contains(s, "fixture-private-value") || strings.Contains(s, endpoint) {
					t.Fatal("credential in container metadata or environment")
				}
			}
			for _, file := range []string{"image.py", "video.py", "music.py", "env-probe"} {
				docker(t, "", "cp", dir+"/"+file, id+":/tmp/"+file)
			}
			before := strings.Count(docker(t, "", "logs", up), "accepted")
			count := 0
			native := "../../../tests/envproxy/"
			docker(t, "", "cp", native+"native.py", id+":/tmp/")
			python := "python3"
			if runtime == RuntimeHermes {
				python = "/opt/venv/hermes/bin/python"
			}
			if runtime == RuntimeClaudeCode {
				docker(t, "", "cp", native+"claude_fixture.py", id+":/tmp/")
			}
			if runtime == RuntimeAntigravity {
				docker(t, "", "cp", native+"agy_fixture.py", id+":/tmp/")
				docker(t, "", "cp", dir+"/skills", id+":/tmp/")
				docker(t, "", "cp", dir+"/build/mock.pem", id+":/tmp/mock.pem")
				docker(t, checks, "exec", "-i", id, "sh", "-c", "cat > /tmp/checks.py")
				python = "/opt/venv/bin/python"
			}
			out := docker(t, "", "exec", "-w", "/tmp", id, "timeout", "45", python, "native.py", name)
			t.Log(out)
			if strings.Contains(out, "fixture-private-value") {
				t.Fatal("credential in tool output")
			}
			expected := 7
			if runtime == RuntimeAntigravity {
				expected = 8 // Shell curl and three native Skill submissions + polls.
			}
			if got := strings.Count(docker(t, "", "logs", up), "accepted") - before - count; got != expected {
				t.Fatalf("native authenticated requests = %d, want %d", got, expected)
			}
			if runtime != RuntimeAntigravity {
				log := docker(t, "", "exec", "-w", "/tmp", id, "sh", "-ec", exerciseScripts)
				if strings.Contains(log, "fixture-private-value") || strings.Contains(docker(t, "", "logs", result.EnvProxyID), "fixture-private-value") {
					t.Fatal("credential in output")
				}
				count = strings.Count(docker(t, "", "logs", up), "accepted") - before - expected
				if count < 7 {
					t.Fatal("missing authorized requests", count)
				}
				_, clients, _ := strings.Cut(log, "clients=")
				t.Logf("%s: %d authenticated requests, %s", name, count, clients)
			}
			if runtime == RuntimeAntigravity {
				if result.EnvProxyID == previousID || strings.Contains(out, "fixture-private-value") ||
					strings.Contains(docker(t, "", "logs", result.EnvProxyID), "fixture-private-value") {
					t.Fatal("reused source proxy or exposed private value")
				}
				t.Log("Antigravity: login TLS unchanged, handles private, 8 authenticated requests (one-time approval, curl + 3 submitted and polled)")
				t.Log("Docker handoff Codex -> Antigravity: same Worker UID, source proxy removed, old handle rejected (401)")
			} else {
				docker(t, "", "exec", id, "python3", "-c", checks)
			}
			if strings.Count(docker(t, "", "logs", up), "accepted") != before+count+expected {
				t.Fatal("unexpected authenticated request")
			}
			if runtime == RuntimeCodex {
				docker(t, "", "stop", "-t", "1", result.EnvProxyID)
				if s, err := d.Status(ctx, name); err != nil || s.EnvProxyID != "" {
					t.Fatal("failed proxy still considered healthy", err)
				}
				docker(t, "", "exec", id, "sh", "-ec", `case "$CUSTOM_API_KEY" in atp_*) ;; *) exit 1 ;; esac
if SERVICE_URL=https://api.test /tmp/env-probe; then exit 1; fi`)
			}
		})
	}
}

const mockProvider = `
from http.server import HTTPServer, BaseHTTPRequestHandler
import ssl, json
class Provider(BaseHTTPRequestHandler):
    def log_message(self, *args): pass
    def do_POST(self): self.do_GET()
    def do_GET(self):
        self.rfile.read(int(self.headers.get("Content-Length", "0")))
        if self.headers.get("Authorization") != "Bearer fixture-private-value" and self.headers.get("X-Custom") != "fixture-private-value":
            self.send_error(401)
            return
        print("accepted", self.command, self.path, flush=True)
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"output":{"task_id":"offline123","task_status":"PENDING"}}).encode())
server = HTTPServer(("",443),Provider)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain("/mock.pem","/key.pem")
server.socket = ctx.wrap_socket(server.socket, server_side=True)
server.serve_forever()
`

const negativeChecks = `
import os, urllib.request, urllib.error
for host, token, status in [("wrong.test", os.environ["CUSTOM_API_KEY"], 502), ("api.test", "another-worker", 401)]:
    req = urllib.request.Request("https://" + host + "/", headers={"X-Custom": token})
    try:
        urllib.request.urlopen(req, timeout=8)
    except urllib.error.HTTPError as e:
        assert e.code == status, e.code
    else:
        raise AssertionError("unexpected successful request")
`

const exerciseScripts = `
test ! -e /envproxy.json
case "$CUSTOM_API_KEY" in atp_*) ;; *) exit 1 ;; esac
test "$CUSTOM_API_KEY" != "$HAPPYWAN_API_KEY"
test -r "$SSL_CERT_FILE"
! grep -q "PRIVATE KEY" "$SSL_CERT_FILE"
python3 music.py --prompt offline-test --state /tmp/state.json --output /tmp/out --wait 0 || test "$?" = 2
for file in video.py image.py; do
    echo offline-test | python3 "$file" start --request-id offlinetest --prompt-file /dev/stdin
    python3 "$file" poll --request-id offlinetest
done
SERVICE_URL=https://api.test ./env-probe
clients="Python Go"
if command -v curl >/dev/null; then
    curl -fsS --max-time 10 -H "X-Custom: $CUSTOM_API_KEY" https://second.test/other >/dev/null
    clients="$clients curl"
fi
if command -v node >/dev/null; then
    node -e 'fetch("https://second.test/node", {headers: {"X-Custom": process.env.CUSTOM_API_KEY}}).then(r => {if (!r.ok) process.exit(1)})'
    clients="$clients Node"
fi
echo "clients=$clients"
`
