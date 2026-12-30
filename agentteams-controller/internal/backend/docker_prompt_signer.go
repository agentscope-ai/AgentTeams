package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

const (
	dockerPromptSignerDir    = "/run/agentteams-prompt-origin"
	dockerPromptSignerSocket = dockerPromptSignerDir + "/signer"
	dockerPromptSignerKey    = "/tmp/agentteams-prompt-origin-key"
)

func dockerPromptSignerName(container string) string {
	hash := sha256.Sum256([]byte(container))
	return "agentteams-prompt-signer-" + hex.EncodeToString(hash[:12])
}

func dockerPromptSignerEnv(runtime string) string {
	switch runtime {
	case RuntimeCodex:
		return "AGENTTEAMS_CODEX_PROMPT_ORIGIN_SIGNER"
	case RuntimeClaudeCode:
		return "AGENTTEAMS_CLAUDE_PROMPT_ORIGIN_SIGNER"
	case RuntimeDeepSeekHarness:
		return "AGENTTEAMS_DSH_PROMPT_ORIGIN_SIGNER"
	case RuntimeQwenPaw:
		return "AGENTTEAMS_QWENPAW_PROMPT_ORIGIN_SIGNER"
	case RuntimeHermes:
		return "AGENTTEAMS_HERMES_PROMPT_ORIGIN_SIGNER"
	case RuntimeOpenHuman:
		return "AGENTTEAMS_OPENHUMAN_PROMPT_ORIGIN_SIGNER"
	}
	return ""
}

var pinnedPromptHarness = regexp.MustCompile(`^[^@[:space:]]+@sha256:[0-9a-f]{64}$`)

func (d *DockerBackend) preparePromptSigner(ctx context.Context, req *CreateRequest, container string, image *dockerImageInfo) bool {
	if d.config.PromptOriginPrivateKey == "" {
		return false
	}
	env := dockerPromptSignerEnv(req.Runtime)
	if env == "" {
		return false
	}
	delete(req.Env, env)
	if req.Env["AGENTTEAMS_AGENT_ROLE"] != "team_leader" {
		return false
	}
	// Both the runtime image and its root startup environment must be trusted.
	// A user-selected image can advertise any capability label.
	worker, ok := req.Owner.(*v1beta1.Worker)
	if !ok || len(worker.Spec.Env) != 0 || worker.Spec.Package != "" {
		return false
	}
	// Keep the protected home when an existing workspace Leader is upgraded.
	// A preview must be pinned by digest in the operator configuration and
	// launched by the exact local ID resolved from that digest.
	allowPreview := worker.Annotations[v1beta1.AnnotationPromptSource] == v1beta1.PromptSourceWorkspace &&
		req.Image == image.ID && pinnedPromptHarness.MatchString(d.HandoffTargetImage(req.Runtime))
	if eligiblePromptImageID(image, d.config.WorkspacePromptDev, allowPreview) == "" ||
		!d.matchesConfiguredHarnessImage(ctx, req.Runtime, req.Image, image.ID) {
		return false
	}
	req.Env[env] = dockerPromptSignerSocket
	req.Volumes = append(req.Volumes, VolumeMount{
		HostPath: dockerPromptSignerName(container), ContainerPath: dockerPromptSignerDir, ReadOnly: true,
	})
	return true
}

func (d *DockerBackend) matchesConfiguredHarnessImage(ctx context.Context, runtime, ref, id string) bool {
	trustedRef := d.HandoffTargetImage(runtime)
	if trustedRef == "" {
		return false
	}
	if ref == trustedRef {
		return true
	}
	trusted, err := d.inspectImage(ctx, trustedRef)
	return err == nil && trusted != nil && trusted.ID == id
}

func (d *DockerBackend) startPromptSigner(ctx context.Context, container, leader string) error {
	// Use the running Controller's own immutable image. A caller-selected
	// Harness image must never receive the deployment's private signing key.
	hostname, err := os.Hostname()
	if err != nil {
		return err
	}
	controller, err := d.WithPrefix("").Status(ctx, hostname)
	if err != nil {
		return err
	}
	if controller.ImageID == "" {
		return fmt.Errorf("could not resolve the embedded Controller image for the prompt signer")
	}
	name := dockerPromptSignerName(container)
	if err := d.stopPromptSigner(ctx, container); err != nil {
		return err
	}
	body, err := json.Marshal(dockerCreatePayload{
		Image: controller.ImageID,
		Entrypoint: []string{"/usr/local/bin/agentteams-controller", "prompt-origin-signer",
			dockerPromptSignerSocket, dockerPromptSignerKey, leader},
		Healthcheck: &dockerHealthcheck{Test: []string{"NONE"}},
		HostConfig: &dockerHostConfig{
			NetworkMode:   "none",
			Binds:         []string{name + ":" + dockerPromptSignerDir},
			RestartPolicy: &dockerRestartPolicy{Name: "unless-stopped"},
			SecurityOpt:   []string{"no-new-privileges"},
		},
		Labels: map[string]string{"agentteams.io/prompt-signer-for": container},
	})
	if err != nil {
		return err
	}
	id, err := d.doCreate(ctx, name, body, false)
	if err != nil {
		return err
	}
	if err := d.writeContainerFileWithMode(ctx, id, dockerPromptSignerKey, d.config.PromptOriginPrivateKey, 0400, 0, 0); err != nil {
		return fmt.Errorf("project prompt signer key: %w", err)
	}
	if err := d.startContainer(ctx, id); err != nil {
		return err
	}
	deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := d.execContainer(deadline, id, "0", []string{"/usr/local/bin/agentteams-controller", "prompt-origin-signer-ready", dockerPromptSignerSocket}); err == nil {
			return nil
		}
		select {
		case <-deadline.Done():
			return fmt.Errorf("waiting for the prompt signer: %w", deadline.Err())
		case <-ticker.C:
		}
	}
}

func (d *DockerBackend) stopPromptSigner(ctx context.Context, container string) error {
	result, err := d.dockerInstanceRequest(ctx, http.MethodDelete, dockerPromptSignerName(container), "?force=true")
	if err != nil {
		return err
	}
	if result != http.StatusNoContent && result != http.StatusNotFound {
		return fmt.Errorf("remove prompt signer: Docker returned HTTP %d", result)
	}
	return nil
}
