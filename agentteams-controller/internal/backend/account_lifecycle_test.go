package backend

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
)

// The test driver supplies a local fixture image and, for Kubernetes, a
// disposable kind cluster. The account helper and task are offline fixtures.
func TestAccountLifecycle(t *testing.T) {
	mode := os.Getenv("AGENTTEAMS_TEST_ACCOUNT_BACKEND")
	if mode == "" {
		t.Skip("run testdata/account/run.sh docker or kind")
	}
	const image = "agentteams-account-fixture:local"
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	id := string(uuid.NewUUID())
	name := "member-" + id[:8]
	prefix := "agentteams-worker-"
	r := accountRequest(RuntimeChatGPT, false)
	r.Name = name
	r.Owner.SetName(name)
	r.Owner.SetUID(types.UID(id))
	r.Env["AGENTTEAMS_WORKER_NAME"] = name
	r.Network = "none"
	var b WorkerBackend
	const ticket = "0123456789abcdef0123456789abcdef"
	var login func(string) (LoginResult, error)
	var cli []string
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	switch mode {
	case "docker":
		r.Runtime, r.Subscription = RuntimeChatGPT, ""
		d := NewDockerBackend(DockerConfig{SocketPath: "/var/run/docker.sock", CodexWorkerImage: image}, prefix)
		b = d
		login = func(action string) (LoginResult, error) {
			return d.ChatGPTLogin(ctx, prefix+name, id, action, ticket, "")
		}
		cli = []string{"docker", "exec", prefix + name}
		defer func() { _ = d.Delete(ctx, name); run("docker", "volume", "rm", nativeVolume(RuntimeChatGPT, id)) }()
	case "kind":
		if !strings.HasPrefix(run("kubectl", "config", "current-context"), "kind-at-account-") || os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
			t.Fatal("expected disposable kind cluster")
		}
		scheme := runtime.NewScheme()
		if err := v1.AddToScheme(scheme); err != nil {
			t.Fatal(err)
		}
		k, err := NewK8sBackend(K8sConfig{Namespace: "default", ControllerName: "ctl", CodexWorkerImage: image, AccountStorageClass: "standard", AccountSize: "1Gi", WorkerCPU: "100m", WorkerMemory: "256Mi"}, prefix, scheme)
		if err != nil {
			t.Fatal(err)
		}
		b = k
		run("kubectl", "create", "sa", prefix+name)
		r.Owner.SetNamespace("default")
		r.Owner.SetUID("")
		raw, err := json.Marshal(map[string]any{
			"apiVersion": v1.SchemeGroupVersion.String(), "kind": "Worker",
			"metadata": map[string]any{"name": name, "labels": r.Owner.GetLabels()},
			"spec":     map[string]string{"runtime": "codex", "subscription": "chatgpt", "model": ""},
		})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, "kubectl", "create", "-f", "-", "-o", "jsonpath={.metadata.uid}")
		cmd.Stdin = strings.NewReader(string(raw))
		uid, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("owner: %s", uid)
		}
		id = strings.TrimSpace(string(uid))
		r.Owner.SetUID(types.UID(id))
		login = func(action string) (LoginResult, error) {
			return k.SubscriptionLogin(ctx, RuntimeChatGPT, false, name, id, action, ticket, "")
		}
		cli = []string{"kubectl", "exec", prefix + name, "--"}
	default:
		t.Fatal("unknown test backend")
	}
	create := func() {
		t.Helper()
		if _, err := b.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
		if mode == "kind" {
			run("kubectl", "wait", "--for=condition=Ready", "pod/"+prefix+name, "--timeout=90s")
		}
	}
	check := func(want bool) {
		t.Helper()
		res, err := login("status")
		if err != nil || res.Authenticated != want {
			t.Fatalf("expected authenticated=%t: %v", want, err)
		}
	}
	task := func() {
		t.Helper()
		if got := run(append(cli, "python", "-I", "/opt/at/account.py", "task", "17", "25")...); got != "42" {
			t.Fatalf("unexpected task output %q", got)
		}
	}
	create()
	check(false)
	if res, err := login("start"); err != nil || res.DeviceCode != "TEST-CODE" {
		t.Fatal("login", err)
	}
	check(true)
	task()
	if err := b.Delete(ctx, name); err != nil {
		t.Fatal(err)
	}
	if mode == "kind" {
		run("kubectl", "wait", "--for=delete", "pod/"+prefix+name, "--timeout=65s")
	}
	create()
	check(true)
	task()
	if _, err := login("logout"); err != nil {
		t.Fatal(err)
	}
	check(false)
}
