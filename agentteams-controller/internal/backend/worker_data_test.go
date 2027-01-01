package backend

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestWorkerDataBackendParity(t *testing.T) {
	k, f, _ := accountFixture(t)
	k.config.WorkerDataStorageClass = "private"
	k.config.WorkerDataSize = "10Gi"
	k.config.WorkerDataInitImage = "init"
	k.config.HermesWorkerImage = "hermes"
	r := accountRequest(RuntimeHermes, false)
	r.Env["GOCACHE"] = "/custom"
	if _, err := k.Create(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	c := accountContainer(f.pods["test"][k.workerPodName(r.Name)])
	env := map[string]string{}
	for _, v := range c.Env {
		env[v.Name] = v.Value
	}
	captured := captureCreateImagesServer(t, http.StatusCreated)
	defer captured.srv.Close()
	d := &DockerBackend{client: &http.Client{Transport: &testTransport{serverURL: captured.srv.URL}}, containerPrefix: "test-worker-"}
	req := CreateRequest{Name: r.Name, Runtime: RuntimeHermes, Image: "hermes", Labels: map[string]string{"agentteams.io/worker": r.Name}, Env: map[string]string{"GOCACHE": "/custom"}}
	if _, err := d.Create(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if captured.dataArchives != 1 || !strings.HasSuffix(captured.binds[0][0], ":/opt/agent-data") {
		t.Fatal("Docker data directory missing")
	}
	found := false
	for _, m := range c.VolumeMounts {
		if m.Name == workerDataVolume && m.MountPath == "/opt/agent-data" && !m.ReadOnly {
			found = true
		}
	}
	if !found {
		t.Fatal("Kubernetes data directory missing")
	}
	dockerEnv := map[string]string{}
	for _, v := range captured.payloads[0].Env {
		key, value, _ := strings.Cut(v, "=")
		dockerEnv[key] = value
	}
	for key, want := range map[string]string{"GOCACHE": "/custom", "GOMODCACHE": "/opt/agent-data/cache/go-mod", "NPM_CONFIG_CACHE": "/opt/agent-data/cache/npm", "PIP_CACHE_DIR": "/opt/agent-data/cache/pip", "UV_CACHE_DIR": "/opt/agent-data/cache/uv"} {
		if env[key] != want || dockerEnv[key] != want {
			t.Errorf("%s differs: Docker %q Kubernetes %q", key, dockerEnv[key], env[key])
		}
	}
}

func TestWorkerDataDockerLive(t *testing.T) {
	image := os.Getenv("AGENTTEAMS_TEST_WORKER_DATA_IMAGE")
	if image == "" {
		t.Skip("requires a local Docker image with sh")
	}
	run := func(args ...string) string {
		t.Helper()
		b, err := exec.Command("docker", args...).Output()
		if err != nil {
			t.Fatalf("docker %s: %v", args[0], err)
		}
		return strings.TrimSpace(string(b))
	}
	sock := run("context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	if !strings.HasPrefix(sock, "unix://") || os.Getenv("DOCKER_HOST") != "" {
		t.Skip("requires local Unix socket context")
	}
	d := NewDockerBackend(DockerConfig{SocketPath: strings.TrimPrefix(sock, "unix://")}, "")
	vol := run("volume", "create")
	defer run("volume", "rm", vol)
	for _, script := range []string{`echo keep > "$dir/marker"`, `test "$(cat "$dir/marker")" = keep`} {
		id := run("create", "--pull=never", "--network=none", "--user", "10302:10302", "-v", vol+":/opt/agent-data", "--entrypoint", "sh", image, "-ec", `cd /opt/agent-data; for dir in tools cache projects; do `+script+`; done; echo passed`)
		defer run("rm", "-f", id)
		if err := d.prepareWorkerData(t.Context(), id, workerDataUID(RuntimeHermes)); err != nil {
			t.Fatal(err)
		}
		if run("start", "-a", id) != "passed" {
			t.Fatal("Worker data check failed")
		}
	}
}

func TestWorkerDataSubscriptionProfiles(t *testing.T) {
	for _, profile := range []string{RuntimeChatGPT, RuntimeQoderSubscription, RuntimeQwenChatGPT, RuntimeDSHChatGPT, RuntimeAntigravity} {
		t.Run(profile, func(t *testing.T) {
			k, f, _ := accountFixture(t)
			k.config.WorkerDataStorageClass, k.config.WorkerDataSize, k.config.WorkerDataInitImage = "private", "10Gi", "init"
			k.config.AntigravityImage, k.config.QoderSubscriptionImage, k.config.QwenChatGPTImage, k.config.DSHChatGPTImage = "anti", "qoder", "qwen", "deepseek"
			r := accountRequest(profile, false)
			if _, err := k.Create(t.Context(), r); err != nil {
				t.Fatal(err)
			}
			pod := f.pods["test"][k.workerPodName(r.Name)]
			uid := 10302
			if profile == RuntimeQoderSubscription {
				uid = 10301
			}
			found := false
			for _, init := range pod.Spec.InitContainers {
				if init.Name == "init-worker-data" && strings.Contains(strings.Join(init.Command, " "), fmt.Sprintf("chown %d:%d ", uid, uid)) {
					found = true
				}
			}
			if !found || !isolatedAccountPod(pod, profile, true) {
				t.Fatal("missing private data init or invalid account isolation")
			}
			captured := captureCreateImagesServer(t, http.StatusCreated)
			defer captured.srv.Close()
			captured.dataUID = uid
			d := newTestDockerBackend(t, captured.srv.URL)
			d.config.AntigravityImage, d.config.QoderSubscriptionImage, d.config.QwenChatGPTImage, d.config.DSHChatGPTImage, d.config.CodexWorkerImage = "anti", "qoder", "qwen", "deepseek", "codex"
			req := CreateRequest{Name: r.Name, Runtime: profile, Owner: r.Owner, Labels: map[string]string{"agentteams.io/worker": r.Name}}
			if _, err := d.Create(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if captured.dataArchives != 1 || len(captured.binds[0]) != 2 || !strings.HasSuffix(captured.binds[0][1], "-volume:/opt/agent-data") {
				t.Fatal("missing private data volume beside native login")
			}
		})
	}
}
