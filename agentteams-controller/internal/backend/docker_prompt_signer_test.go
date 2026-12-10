package backend

import (
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

func TestPreparePromptSignerRequiresTrustedLeaderStartup(t *testing.T) {
	const imageRef = "local/codex:1.3.1"
	d := NewDockerBackend(DockerConfig{CodexWorkerImage: imageRef, PromptOriginPrivateKey: "controller-only-key"}, "")
	image := &dockerImageInfo{ID: "sha256:fixture"}
	image.Config.Labels = map[string]string{
		"io.agentteams.harness.version": "1.3.1", "io.agentteams.harness.prompt-source": "workspace-v1",
	}
	for _, tc := range []struct {
		name, role, agentPackage string
		env                      map[string]string
		want                     bool
	}{
		{name: "standard leader", role: "team_leader", want: true},
		{name: "worker", role: "worker"},
		{name: "custom startup", role: "team_leader", env: map[string]string{"PATH": "/workspace/bin"}},
		{name: "custom package", role: "team_leader", agentPackage: "file:///package"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := &v1beta1.Worker{Spec: v1beta1.WorkerSpec{Env: tc.env, Package: tc.agentPackage}}
			signerEnv := dockerPromptSignerEnv(RuntimeCodex)
			req := CreateRequest{Owner: owner, Runtime: RuntimeCodex, Image: imageRef, Env: map[string]string{
				"AGENTTEAMS_AGENT_ROLE": tc.role, signerEnv: "/user/signer",
			}}
			if got := d.preparePromptSigner(t.Context(), &req, "agent", image); got != tc.want {
				t.Fatalf("configured signer = %t, want %t", got, tc.want)
			}
			if tc.want {
				if req.Env[signerEnv] != dockerPromptSignerSocket || len(req.Volumes) != 1 || !req.Volumes[0].ReadOnly {
					t.Fatalf("expected only a read-only signer socket, got %+v", req)
				}
			} else if _, exists := req.Env[signerEnv]; exists {
				t.Fatal("untrusted signer address survived")
			}
		})
	}
}
