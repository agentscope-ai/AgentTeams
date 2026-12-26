package backend

import (
	"context"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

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
