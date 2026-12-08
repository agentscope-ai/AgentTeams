package backend

import (
	"context"
	"path"
	"regexp"
	"strings"

	version "k8s.io/apimachinery/pkg/util/version"
)

const promptMigrationRelease = "1.3.0"

var (
	promptMigrationMinimum = version.MustParseSemantic(promptMigrationRelease)
	promptMigrationDVTag   = regexp.MustCompile(`^1\.3\.0-DV(?:-[A-Za-z0-9]+(?:[._-][A-Za-z0-9]+)*)?$`)
)

func promptMigrationImageVersion(image string, allowDV bool) bool {
	taggedImage, _, _ := strings.Cut(image, "@")
	_, tag, hasTag := strings.Cut(path.Base(taggedImage), ":")
	if !hasTag || len(tag) > 128 || strings.ContainsAny(tag, " \t\r\n+") {
		return false
	}
	if allowDV && promptMigrationDVTag.MatchString(tag) {
		return true
	}
	release, err := version.ParseSemantic(tag)
	return err == nil && release.PreRelease() == "" && release.GreaterThan(promptMigrationMinimum)
}

// WorkspacePromptMigrationImage checks a locally resolved target image. An empty
// ID means the image is ineligible. A caller must launch the returned image ID,
// since a tag can change between inspection and startup. Only the local test
// caller may allow DV tags.
func (d *DockerBackend) WorkspacePromptMigrationImage(ctx context.Context, runtime, image string, allowDV bool) (string, error) {
	if !SupportsWorkspacePrompt(runtime) || !promptMigrationImageVersion(image, allowDV) {
		return "", nil
	}
	info, err := d.inspectImage(ctx, image)
	if err != nil || info == nil {
		return "", err
	}
	if info.Config.Labels["io.agentteams.harness.prompt-source"] != "workspace-v1" {
		return "", nil
	}
	return info.ID, nil
}
