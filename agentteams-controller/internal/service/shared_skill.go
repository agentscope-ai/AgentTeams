package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// SkillFingerprint includes nested resources and deletions. Normal reconciles
// only need object listings, even for large packages.
func SkillFingerprint(ctx context.Context, store oss.StorageClient, prefix string) (string, error) {
	hash := sha256.New()
	empty := true
	for cursor := ""; ; {
		entries, next, err := store.ListObjectsRecursive(ctx, prefix, cursor, 1000)
		if err != nil {
			return "", err
		}
		for _, obj := range entries {
			if strings.HasSuffix(obj.Name, "/") {
				continue
			}
			tag := obj.ETag
			if tag == "" {
				content, err := store.GetObject(ctx, prefix+obj.Name)
				if err != nil {
					return "", err
				}
				tag = fmt.Sprintf("%x", sha256.Sum256(content))
			}
			fmt.Fprintf(hash, "%q %d %q\n", obj.Name, obj.Size, tag)
			empty = false
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if empty {
		return "", nil
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

// RefreshSharedSkill respects team overrides. Before the first tracked
// distribution, only a copy matching the previous catalog is safe to replace.
func (d *Deployer) RefreshSharedSkill(ctx context.Context, worker, team, skill, previous string) error {
	source, err := d.skillSource(ctx, team, skill)
	if err != nil || !strings.HasPrefix(source, "agents/global/skills/") {
		return err
	}
	return d.materializeSkill(ctx, worker, source, skill, previous)
}
