package backend

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestWorkspaceLeaderPreviewRequiresOperatorPinnedImage(t *testing.T) {
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const trusted = "registry.example/qwenpaw@" + digest
	const imageID = "sha256:resolved-platform"
	for _, tc := range []struct {
		name, ref, source, resolved string
		want                        bool
	}{
		{"pinned workspace leader", trusted, "workspace-v1", imageID, true},
		{"different inspected ID", trusted, "workspace-v1", "sha256:other", false},
		{"movable tag", "registry.example/qwenpaw:preview", "workspace-v1", imageID, false},
		{"legacy leader", trusted, "", imageID, false},
		{"malformed digest", "registry.example/qwenpaw@sha256:bad", "workspace-v1", imageID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/images/"+tc.ref+"/json" {
					t.Errorf("unexpected %s", r.URL.Path)
				}
				fmt.Fprintf(w, `{"Id":%q}`, tc.resolved)
			}))
			t.Cleanup(daemon.Close)
			d := newTestDockerBackend(t, daemon.URL)
			d.config.QwenPawWorkerImage = tc.ref
			d.config.PromptOriginPrivateKey = "test-only"
			image := &dockerImageInfo{ID: imageID}
			image.Config.Labels = map[string]string{"io.agentteams.harness.version": "v1.3.2-preview-0b07bfd9", "io.agentteams.harness.prompt-source": "workspace-v1"}
			worker := &v1beta1.Worker{}
			worker.Annotations = map[string]string{v1beta1.AnnotationPromptSource: tc.source}
			req := CreateRequest{Owner: worker, Runtime: RuntimeQwenPaw, Image: imageID, Env: map[string]string{"AGENTTEAMS_AGENT_ROLE": "team_leader"}}
			if got := d.preparePromptSigner(t.Context(), &req, "leader", image); got != tc.want {
				t.Fatalf("signer configured = %v, want %v", got, tc.want)
			}
			if tc.want && (req.Env[dockerPromptSignerEnv(RuntimeQwenPaw)] != dockerPromptSignerSocket || len(req.Volumes) != 1 || !req.Volumes[0].ReadOnly) {
				t.Fatal("protected workspace startup lost its signer socket")
			}
		})
	}
}
