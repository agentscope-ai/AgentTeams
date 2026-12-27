package backend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

func TestChatGPTAccountBoundary(t *testing.T) {
	for _, code := range []string{"ABCD-1234", "ABCD-12345"} {
		if !deviceCodePattern.MatchString(code) {
			t.Fatal("valid device code shape rejected")
		}
	}
	if deviceCodePattern.MatchString("ABCD-12345?redirect") {
		t.Fatal("unsafe challenge accepted")
	}
	d := &DockerBackend{config: DockerConfig{CodexWorkerImage: "trusted"}}
	member := &v1.Worker{}
	member.UID = "one"
	for _, role := range []string{"worker", "team_leader", "manager"} {
		req := CreateRequest{Runtime: RuntimeChatGPT, Owner: member, Env: map[string]string{
			"AGENTTEAMS_AGENT_ROLE": role, "OPENAI_API_KEY": "fake", "CODEX_HOME": "unsafe",
			"CODEX_AUTH_FILE": "unsafe", "OPENAI_BASE_URL": "unsafe", "AGENTTEAMS_WORKER_GATEWAY_KEY": "private",
		}, Volumes: []VolumeMount{{ContainerPath: "/opt/at"}}}
		if d.prepareNativeAccount(context.Background(), &req) == nil || req.Image != "trusted" ||
			req.Env["AGENTTEAMS_CODEX_SUBSCRIPTION"] != "1" || req.Env["AGENTTEAMS_AGENT_ROLE"] != role {
			t.Fatal("missing isolation", role)
		}
		for _, key := range []string{"CODEX_AUTH_FILE", "OPENAI_API_KEY", "CODEX_HOME", "OPENAI_BASE_URL", "AGENTTEAMS_WORKER_GATEWAY_KEY"} {
			if _, ok := req.Env[key]; ok {
				t.Fatal("unsafe environment", key)
			}
		}
	}
	if _, err := d.ChatGPTLogin(context.Background(), "dev", "one", "submit", "", "code"); err == nil {
		t.Fatal("client-submitted code accepted")
	}
	if IsSubscription(RuntimeCodex) || nativeVolume(RuntimeChatGPT, "one") == nativeVolume(RuntimeAntigravity, "one") {
		t.Fatal("runtime collision")
	}
}

func TestNativeAccountIsolation(t *testing.T) {
	a := nativeVolume(RuntimeAntigravity, "one")
	if a != nativeVolume(RuntimeAntigravity, "one") || a == nativeVolume(RuntimeAntigravity, "two") || a == nativeVolume("other", "one") {
		t.Fatal("unexpected native volume scope")
	}
	d := &DockerBackend{config: DockerConfig{AntigravityImage: "trusted"}}
	member := &v1.Worker{}
	member.UID = "one"
	req := CreateRequest{Runtime: RuntimeAntigravity, Owner: member, Image: "untrusted"}
	if d.prepareNativeAccount(context.Background(), &req) == nil {
		t.Fatal("untrusted image accepted")
	}
	req.Image = ""
	req.Volumes = []VolumeMount{{ContainerPath: "/var/lib/antigravity/home"}}
	req.Env = map[string]string{"PATH": "x", "GEMINI_API_KEY": "x", "AGENTTEAMS_WORKER_GATEWAY_KEY": "x", "TEAMHARNESS_RUNTIME_CONFIG": "x", "AGENTTEAMS_WORKER_NAME": "ok"}
	if d.prepareNativeAccount(context.Background(), &req) == nil || len(req.Env) != 1 || req.Env["AGENTTEAMS_WORKER_NAME"] != "ok" {
		t.Fatal("credential mount or launch environment overridden")
	}
	req.Env = map[string]string{
		"AGENTTEAMS_AGENT_ROLE": "manager", "AGENTTEAMS_WORKER_MATRIX_TOKEN": "matrix",
		"AGENTTEAMS_WORKER_GATEWAY_KEY": "member", "AGENTTEAMS_AI_GATEWAY_URL": "http://gw",
		"AGENTTEAMS_OTEL_ENABLED": "true", "GEMINI_API_KEY": "forbidden",
	}
	if d.prepareNativeAccount(context.Background(), &req) == nil || req.Env["AGENTTEAMS_MANAGER_MATRIX_TOKEN"] != "matrix" ||
		req.Env["AGENTTEAMS_MCP_CONSUMER"] != "member" || req.Env["AGENTTEAMS_WORKER_GATEWAY_KEY"] != "" ||
		req.Env["GEMINI_API_KEY"] != "" || req.Env["AGENTTEAMS_OTEL_ENABLED"] != "true" {
		t.Fatal("incorrect Manager Matrix, MCP or telemetry projection")
	}
}

func TestNativeAccountRejectsUnsupportedBackends(t *testing.T) {
	for _, b := range []WorkerBackend{&SandboxBackend{}, &K8sBackend{}} {
		if _, err := b.Create(context.Background(), CreateRequest{RuntimeFallback: RuntimeAntigravity}); err == nil {
			t.Fatal("native account accepted without Docker isolation")
		}
	}
	req := CreateRequest{Runtime: RuntimeCodex, Volumes: []VolumeMount{{HostPath: nativeVolume(RuntimeAntigravity, "other")}}}
	if _, err := (&DockerBackend{}).Create(context.Background(), req); err == nil {
		t.Fatal("foreign native account mounted")
	}
}

func TestNativeGoogleLoginURL(t *testing.T) {
	const prefix = "/v3/signin/"
	const base = "https://accounts.google.com"
	if !validGoogleLoginURL(base+prefix+"accountchooser?continue=https%3A%2F%2Fantigravity.google", prefix) ||
		!validGoogleLoginURL(base+"/o/oauth2/v2/auth?state=opaque", "/o/oauth2/") {
		t.Fatal("expected official sign-in links")
	}
	for _, raw := range []string{
		base + "/o/oauth2/v2/auth", base + ".invalid/v3/signin/check", base + "@invalid.test/v3/signin/check",
		"https://other@accounts.google.com/v3/signin/check", "http://accounts.google.com/v3/signin/check",
		base + prefix + "../../other", base + prefix + "%2e%2e/other", base + prefix + "check\\other",
	} {
		if validGoogleLoginURL(raw, prefix) {
			t.Errorf("accepted unexpected verification link %q", raw)
		}
	}
}

func TestNativeAccountProxy(t *testing.T) {
	d := &DockerBackend{config: DockerConfig{AntigravityImage: "trusted", CodexWorkerImage: "codex"}}
	member := &v1.Worker{}
	member.UID = "one"
	t.Setenv("HTTPS_PROXY", "http://ambient:8080")
	t.Setenv("AGENTTEAMS_ANTIGRAVITY_HTTPS_PROXY", "http://egress:8888")
	t.Setenv("AGENTTEAMS_ANTIGRAVITY_NO_PROXY", "corp.example")
	t.Setenv("AGENTTEAMS_ANTIGRAVITY_HTTP_PROXY", "")
	t.Setenv("AGENTTEAMS_ANTIGRAVITY_ALL_PROXY", "")
	for _, runtime := range []string{RuntimeAntigravity, RuntimeChatGPT} {
		req := CreateRequest{Runtime: runtime, Owner: member, Env: map[string]string{
			"HTTPS_PROXY": "http://untrusted", "AT_LOGIN_HTTP_PROXY": "http://untrusted",
			"AGENTTEAMS_MATRIX_URL": "https://matrix:8008", "AGENTTEAMS_CONTROLLER_URL": "http://controller:8080", "AGENTTEAMS_FS_ENDPOINT": "http://storage:9000"},
			Volumes: []VolumeMount{{ContainerPath: "/"}}}
		if err := d.prepareNativeAccount(context.Background(), &req); err == nil {
			t.Fatal("root mount accepted")
		}
		if req.Env["HTTPS_PROXY"] != "" || req.Env["AT_LOGIN_HTTP_PROXY"] != "" {
			t.Fatal("untrusted proxy survived")
		}
		if runtime == RuntimeAntigravity {
			if req.Env["AT_LOGIN_HTTPS_PROXY"] != "http://egress:8888" || req.Env["AT_LOGIN_NO_PROXY"] != "localhost,127.0.0.1,::1,matrix,controller,storage,corp.example" {
				t.Fatal("missing operator proxy or bypass")
			}
		} else if req.Env["AT_LOGIN_HTTPS_PROXY"] != "" {
			t.Fatal("cross-runtime proxy")
		}
	}
}

func TestLoginProxyRejectsCredentials(t *testing.T) {
	t.Setenv("TEST_LOGIN_HTTP_PROXY", "http://user:secret@proxy:8080")
	if err := projectLoginProxy(&CreateRequest{}, "TEST_LOGIN_"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("proxy credentials accepted or disclosed")
	}
}

func TestQoderAccountBoundary(t *testing.T) {
	const link = "https://qoder.com/device/selectAccounts?challenge=a&challenge_method=S256&nonce=c&machine_id=d&client_id=e"
	if !validQoderURL(link) || IsSubscription(RuntimeQoder) || !WorkerSubscription(RuntimeQoderSubscription) || BrowserSubscription(RuntimeQoderSubscription) {
		t.Fatal("wrong login flow")
	}
	for _, bad := range []string{link + "#extra", link + "&next=bad", link + "&nonce=b", "https://qoder.com/device/selectAccounts", "https://bad.example/" + link} {
		if validQoderURL(bad) {
			t.Fatal("accepted invalid Qoder link")
		}
	}
	d := &DockerBackend{config: DockerConfig{QoderSubscriptionImage: "trusted"}}
	member := &v1.Worker{}
	member.UID = "one"
	req := CreateRequest{Runtime: RuntimeQoderSubscription, Owner: member, Env: map[string]string{
		"AGENTTEAMS_AGENT_ROLE": "worker", "QODER_CONFIG_DIR": "unsafe", "QODER_PERSONAL_ACCESS_TOKEN": "unsafe",
		"AGENTTEAMS_WORKER_GATEWAY_KEY": "private", "AGENTTEAMS_AI_GATEWAY_URL": "http://gateway",
	}, Volumes: []VolumeMount{{ContainerPath: "/opt/at"}}}
	if d.prepareNativeAccount(context.Background(), &req) == nil || req.Image != "trusted" || req.Env["AGENTTEAMS_QODER_SUBSCRIPTION"] != "1" || req.Env["AGENTTEAMS_MCP_CONSUMER"] != "private" {
		t.Fatal("account isolation missing")
	}
	for _, k := range []string{"QODER_CONFIG_DIR", "QODER_PERSONAL_ACCESS_TOKEN", "AGENTTEAMS_WORKER_GATEWAY_KEY"} {
		if _, ok := req.Env[k]; ok {
			t.Fatal("unsafe environment", k)
		}
	}
}

func TestAntigravityPinnedAccountImage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/images/operator/antigravity:release/json" {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write([]byte(`{"Id":"sha256:expected"}`))
	}))
	defer server.Close()
	d := newTestDockerBackend(t, server.URL)
	d.config.AntigravityImage = "operator/antigravity:release"
	ctx := context.Background()
	if !d.trustedSubscriptionDigest(ctx, RuntimeAntigravity, "sha256:expected") {
		t.Fatal("configured Antigravity image rejected after migration")
	}
	for _, ref := range []string{"sha256:other", "other:release", ""} {
		if d.trustedSubscriptionDigest(ctx, RuntimeAntigravity, ref) {
			t.Fatalf("unexpected trust for %q", ref)
		}
	}
	d.config.AntigravityImage = "operator/antigravity:missing"
	if d.trustedSubscriptionDigest(ctx, RuntimeAntigravity, "sha256:expected") {
		t.Fatal("an unresolved image must fail closed")
	}
}
