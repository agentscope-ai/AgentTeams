package agentconfig

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

func TestWorkspacePromptMigrationWithDockerImages(t *testing.T) {
	tag := os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_DV_TAG")
	if tag == "" {
		t.Skip("requires the six local Harness images tagged for the migration fixture")
	}
	socket, endpoint := os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_DOCKER_SOCKET"), os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_S3")
	if socket == "" || endpoint == "" {
		t.Fatal("the Docker image migration fixture requires a Docker socket and a MinIO endpoint")
	}
	docker := backend.NewDockerBackend(backend.DockerConfig{SocketPath: socket}, "")
	for _, harness := range []struct{ runtime, repository string }{
		{backend.RuntimeCodex, "codex"},
		{backend.RuntimeClaudeCode, "claudecode"},
		{backend.RuntimeDeepSeekHarness, "dsh"},
		{backend.RuntimeQwenPaw, "qwenpaw"},
		{backend.RuntimeHermes, "hermes"},
		{backend.RuntimeOpenHuman, "openhuman"},
	} {
		t.Run(harness.runtime, func(t *testing.T) {
			image := "agentteams/protected-" + harness.repository + ":" + tag
			if id, err := docker.WorkspacePromptMigrationImage(t.Context(), harness.runtime, image, false); err != nil || id != "" {
				t.Fatalf("DV image accepted outside local test mode: %q (%v)", id, err)
			}
			id, err := docker.WorkspacePromptMigrationImage(t.Context(), harness.runtime, image, true)
			if err != nil || id == "" {
				t.Fatalf("could not resolve eligible DV image %s: %q (%v)", image, id, err)
			}
			t.Logf("eligible image %s -> %s", image, id)
			storage := oss.NewMinIOClient(oss.Config{
				Endpoint: endpoint, AccessKey: "prompt-fixture", SecretKey: "prompt-fixture-password",
				Bucket: fmt.Sprintf("prompt-dv-%s-%d", harness.repository, time.Now().UnixNano()),
			})
			if err := storage.EnsureBucket(t.Context()); err != nil {
				t.Fatal(err)
			}
			exerciseUserPromptMigration(t, storage)
		})
	}
}
