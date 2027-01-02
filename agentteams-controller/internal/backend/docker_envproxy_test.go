package backend

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/pkg/envproxy"
)

func TestPrivateEnvFailsClosed(t *testing.T) {
	d := NewDockerBackend(DockerConfig{EnvProxyImageID: "untrusted:latest"}, "")
	ctx := context.Background()
	if _, err := d.envProxyImage(ctx); err == nil {
		t.Fatal("mutable image reference accepted")
	}
	for _, network := range []string{"host", "none", "container:other", "", "bridge"} {
		req := CreateRequest{Network: network, PrivateEnv: map[string]string{"API_KEY": "fixture-secret"}}
		if _, err := d.prepareEnvProxy(ctx, "worker", &req, false); err == nil || len(req.Env) > 0 {
			t.Fatal("unsafe network accepted")
		}
		body, _ := json.Marshal(req)
		if strings.Contains(string(body), "fixture-secret") {
			t.Fatal("private env in serialized create request")
		}
	}
	req := CreateRequest{Network: "isolated", PrivateEnv: map[string]string{"X": "secret"}, Env: map[string]string{"X": "ordinary"}}
	if _, err := d.prepareEnvProxy(ctx, "worker", &req, false); err == nil || req.Env["X"] != "ordinary" {
		t.Fatal("duplicate variable not rejected")
	}
}

func TestBashProjectionContainsOnlyHandles(t *testing.T) {
	private := map[string]string{"EXAMPLE_KEY": "unprintable", "OTHER_BASE_URL": "https://tenant.example.org/api"}
	env, config, err := envproxy.Project(private)
	if err != nil {
		t.Fatal(err)
	}
	req := CreateRequest{PrivateEnv: private, Env: env}
	handles, err := publicHandles(req, config)
	if err != nil || !strings.Contains(handles, env["EXAMPLE_KEY"]) || !strings.Contains(handles, env["OTHER_BASE_URL"]) ||
		strings.Contains(handles, "unprintable") || strings.Contains(handles, "tenant") {
		t.Fatal("invalid project handles")
	}
	if _, err := publicHandles(CreateRequest{PrivateEnv: private, Env: private}, config); err == nil {
		t.Fatal("raw values accepted as handles")
	}
	script, err := bashProjection(req, config)
	if err != nil || !strings.Contains(script, env["EXAMPLE_KEY"]) || strings.Contains(script, "unprintable") || strings.Contains(script, "tenant") {
		t.Fatal("invalid Bash projection")
	}
	env["BAD-NAME"] = env["EXAMPLE_KEY"]
	private["BAD-NAME"] = "unprintable"
	if _, err := bashProjection(req, config); err == nil {
		t.Fatal("invalid shell variable accepted")
	}
}
