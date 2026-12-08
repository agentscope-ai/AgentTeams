package backend

import (
	"context"
	"regexp"
	"strings"

	version "k8s.io/apimachinery/pkg/util/version"
)

const promptMigrationRelease = "1.3.0"

var (
	promptMigrationMinimum = version.MustParseSemantic(promptMigrationRelease)
	promptMigrationDVTag   = regexp.MustCompile(`^1\.3\.0-DV(?:-[A-Za-z0-9]+(?:[._-][A-Za-z0-9]+)*)?$`)
)

func promptMigrationImageVersion(imageVersion string, allowDV bool) bool {
	if imageVersion != strings.TrimSpace(imageVersion) {
		return false
	}
	if allowDV && promptMigrationDVTag.MatchString(imageVersion) {
		return true
	}
	release, err := version.ParseSemantic(imageVersion)
	return err == nil && release.PreRelease() == "" && release.GreaterThan(promptMigrationMinimum)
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
	labels := info.Config.Labels
	if labels["io.agentteams.harness.prompt-source"] != "workspace-v1" ||
		!promptMigrationImageVersion(labels["io.agentteams.harness.version"], allowDV) {
		return "", nil
	}
	return info.ID, nil
}
