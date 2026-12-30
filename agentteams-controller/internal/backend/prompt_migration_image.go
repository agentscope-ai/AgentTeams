package backend

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	version "k8s.io/apimachinery/pkg/util/version"
)

const promptMigrationRelease = "1.3.0"

var (
	promptMigrationMinimum = version.MustParseSemantic(promptMigrationRelease)
	promptPreviewTag       = regexp.MustCompile(`^preview(?:-[0-9a-f]{8,40})?$`)
	promptMigrationDVTag   = regexp.MustCompile(`^1\.3\.0-DV(?:-[A-Za-z0-9]+(?:[._-][A-Za-z0-9]+)*)?$`)
)

func eligiblePromptVersion(imageVersion string, allowDV, allowPreview bool) bool {
	if imageVersion != strings.TrimSpace(imageVersion) {
		return false
	}
	if allowDV && promptMigrationDVTag.MatchString(imageVersion) {
		return true
	}
	release, err := version.ParseSemantic(imageVersion)
	return err == nil && release.GreaterThan(promptMigrationMinimum) &&
		(release.PreRelease() == "" || (allowPreview && promptPreviewTag.MatchString(release.PreRelease())))
}

// WorkspacePromptMigrationImage checks a locally resolved target image. An empty
// ID means the image is ineligible. A caller must launch the returned image ID,
// since a tag can change between inspection and startup. Only the local test
// caller may allow DV versions.
func (d *DockerBackend) WorkspacePromptMigrationImage(ctx context.Context, runtime, image string, allowDV bool) (string, error) {
	if !SupportsWorkspacePrompt(runtime) {
		return "", nil
	}
	info, err := d.inspectImage(ctx, image)
	if err != nil || info == nil {
		return "", err
	}
	return workspacePromptImageID(info, allowDV), nil
}

func workspacePromptImageID(info *dockerImageInfo, allowDV bool) string {
	return eligiblePromptImageID(info, allowDV, false)
}

func eligiblePromptImageID(info *dockerImageInfo, allowDV, allowPreview bool) string {
	labels := info.Config.Labels
	if labels["io.agentteams.harness.prompt-source"] != "workspace-v1" ||
		!eligiblePromptVersion(labels["io.agentteams.harness.version"], allowDV, allowPreview) {
		return ""
	}
	return info.ID
}

// WorkspacePromptTargetImage verifies Docker replacements for workspace prompt
// Agents. Use the image ID in Create so a movable tag cannot change the image
// after its capabilities have been verified.
func WorkspacePromptTargetImage(ctx context.Context, wb WorkerBackend, owner metav1.Object, runtime, image string) (string, error) {
	if owner == nil || owner.GetAnnotations()[v1beta1.AnnotationPromptSource] != v1beta1.PromptSourceWorkspace {
		return image, nil
	}
	if !SupportsWorkspacePrompt(runtime) {
		return "", fmt.Errorf("Harness %q does not support workspace prompts", runtime)
	}
	if wb.Name() != "docker" {
		return image, nil
	}
	resolver, ok := wb.(interface {
		ResolveWorkspacePromptImage(context.Context, string, string) (string, error)
	})
	if !ok {
		return "", fmt.Errorf("Docker backend cannot verify the workspace prompt image")
	}
	return resolver.ResolveWorkspacePromptImage(ctx, runtime, image)
}

func (d *DockerBackend) ResolveWorkspacePromptImage(ctx context.Context, runtime, image string) (string, error) {
	if !SupportsWorkspacePrompt(runtime) {
		return "", fmt.Errorf("Harness %q does not support workspace prompts", runtime)
	}
	// Only replacements of existing workspace Agents may use preview builds.
	id, err := d.preparePromptImage(ctx, runtime, image, true)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", fmt.Errorf("image %q does not declare workspace prompt support and an eligible release version", image)
	}
	return id, nil
}

// PrepareWorkspacePromptMigrationImage resolves the requested Docker image
// before touching the source. An ineligible image retains the legacy prompt.
func (d *DockerBackend) PrepareWorkspacePromptMigrationImage(ctx context.Context, runtime, image string) (string, error) {
	if !SupportsWorkspacePrompt(runtime) {
		return "", nil
	}
	return d.preparePromptImage(ctx, runtime, image, false)
}

func (d *DockerBackend) preparePromptImage(ctx context.Context, runtime, image string, allowPreview bool) (string, error) {
	if image == "" {
		image = d.HandoffTargetImage(runtime)
	}
	if image == "" {
		return "", fmt.Errorf("no workspace prompt image configured for Harness %q", runtime)
	}
	info, err := d.ensureImage(ctx, image)
	if err != nil {
		return "", fmt.Errorf("resolve workspace prompt image %q: %w", image, err)
	}
	return eligiblePromptImageID(info, d.config.WorkspacePromptDev, allowPreview), nil
}
