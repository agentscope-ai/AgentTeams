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
}
