package agentconfig

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

type UserPromptMigrationPreview struct {
	Content  string `json:"content"`
	Revision string `json:"revision"`
}

type legacyPromptSnapshot struct {
	Files  [3]UserPrompt
	Inline LegacyPromptFiles
}

var legacyPromptNames = [...]string{"IDENTITY.md", "SOUL.md", UserPromptFilename}

var ErrLegacyPromptConflict = errors.New("legacy workspace and inline prompt differ")

func (s UserPromptStore) legacySnapshot(ctx context.Context, name string, inline LegacyPromptFiles) (legacyPromptSnapshot, error) {
	canonical, err := userPromptKey(name)
	if err != nil {
		return legacyPromptSnapshot{}, err
	}
	prefix := strings.TrimSuffix(canonical, UserPromptFilename)
	snapshot := legacyPromptSnapshot{Inline: inline}
	for i, filename := range legacyPromptNames {
		value, err := s.readObject(ctx, prefix+filename)
		if err != nil && !os.IsNotExist(err) {
			return legacyPromptSnapshot{}, fmt.Errorf("read %s: %w", filename, err)
		}
		snapshot.Files[i] = value
	}
	return snapshot, nil
}

func legacyPreview(snapshot legacyPromptSnapshot) (UserPromptMigrationPreview, []byte, error) {
	inline := [...]string{snapshot.Inline.Identity, snapshot.Inline.Soul, snapshot.Inline.Agents}
	var selected [3]string
	for i, file := range snapshot.Files {
		if err := validateUserPrompt(inline[i]); err != nil {
			return UserPromptMigrationPreview{}, nil, err
		}
		workspace, err := removeGeneratedPromptSections(file.Content)
		if err != nil {
			return UserPromptMigrationPreview{}, nil, err
		}
		oldInline, err := removeGeneratedPromptSections(inline[i])
		if err != nil {
			return UserPromptMigrationPreview{}, nil, err
		}
		selected[i] = workspace
		if file.ETag == "" || (strings.TrimSpace(workspace) == "" && file.Content != "") {
			selected[i] = oldInline
		} else if strings.TrimSpace(oldInline) != "" && strings.Trim(oldInline, "\r\n") != strings.Trim(workspace, "\r\n") {
			// Legacy Hermes and CoPaw prepended the inline identity to SOUL.md.
			// Split that exact projection so identity is included only once.
			identity := strings.TrimSpace(inline[0])
			if legacyPromptNames[i] != "SOUL.md" || identity == "" ||
				strings.Trim(workspace, "\r\n") != identity+"\n\n"+strings.TrimSpace(oldInline) {
				return UserPromptMigrationPreview{}, nil, fmt.Errorf("%w: %s", ErrLegacyPromptConflict, legacyPromptNames[i])
			}
			selected[i] = oldInline
		}
	}
	content, err := MergeLegacyUserPrompt(LegacyPromptFiles{Identity: selected[0], Soul: selected[1], Agents: selected[2]})
	if err != nil {
		return UserPromptMigrationPreview{}, nil, err
	}
	backup, err := json.Marshal(snapshot)
	if err != nil {
		return UserPromptMigrationPreview{}, nil, err
	}
	return UserPromptMigrationPreview{Content: content, Revision: fmt.Sprintf("%x", sha256.Sum256(backup))}, backup, nil
}

// PreviewLegacyMigration is read-only. The revision covers both the raw
// workspace files and legacy inline values, including the source validators.
func (s UserPromptStore) PreviewLegacyMigration(ctx context.Context, name string, inline LegacyPromptFiles) (UserPromptMigrationPreview, error) {
	snapshot, err := s.legacySnapshot(ctx, name, inline)
	if err != nil {
		return UserPromptMigrationPreview{}, err
	}
	preview, _, err := legacyPreview(snapshot)
	return preview, err
}

// ApplyLegacyMigration requires quiesced legacy writers. It backs up the
// sources before the canonical compare-and-swap and retains the old files.
// Activating workspace-v1 is the caller's separate resource update.
func (s UserPromptStore) ApplyLegacyMigration(ctx context.Context, name, revision string, inline LegacyPromptFiles) (UserPrompt, error) {
	if _, err := userPromptKey(name); err != nil {
		return UserPrompt{}, err
	}
	if _, err := hex.DecodeString(revision); len(revision) != sha256.Size*2 || err != nil {
		return UserPrompt{}, ErrInvalidUserPrompt
	}
	key := "prompt-migrations/" + name + "/" + revision + ".json"
	current, err := s.legacySnapshot(ctx, name, inline)
	if err != nil {
		return UserPrompt{}, err
	}
	currentPrompt := current.Files[2]
	backup, err := s.Storage.GetObject(ctx, key)
	var plan UserPromptMigrationPreview
	switch {
	case err == nil:
		var source legacyPromptSnapshot
		if fmt.Sprintf("%x", sha256.Sum256(backup)) != revision || json.Unmarshal(backup, &source) != nil {
			return UserPrompt{}, fmt.Errorf("migration backup does not match its revision")
		}
		plan, _, err = legacyPreview(source)
		if err != nil {
			return UserPrompt{}, err
		}
		if source.Inline != current.Inline || source.Files[0] != current.Files[0] || source.Files[1] != current.Files[1] {
			return UserPrompt{}, oss.ErrPreconditionFailed
		}
		if currentPrompt.ETag != "" && currentPrompt.Content == plan.Content {
			return currentPrompt, nil
		}
		if source.Files[2] != currentPrompt {
			return UserPrompt{}, oss.ErrPreconditionFailed
		}
	case os.IsNotExist(err):
		plan, backup, err = legacyPreview(current)
		if err != nil {
			return UserPrompt{}, err
		}
		if plan.Revision != revision {
			return UserPrompt{}, oss.ErrPreconditionFailed
		}
		strict, ok := s.Storage.(interface {
			PutObjectIfNoneMatchStrict(context.Context, string, []byte) error
		})
		if !ok {
			return UserPrompt{}, oss.ErrConditionalUnsupported
		}
		if err := strict.PutObjectIfNoneMatchStrict(ctx, key, backup); err != nil && !errors.Is(err, oss.ErrPreconditionFailed) {
			return UserPrompt{}, err
		}
	default:
		return UserPrompt{}, err
	}
	if currentPrompt.ETag == "" {
		err = s.Create(ctx, name, plan.Content)
	} else {
		err = s.Replace(ctx, name, plan.Content, currentPrompt.ETag)
	}
	if err != nil && !errors.Is(err, oss.ErrPreconditionFailed) {
		return UserPrompt{}, err
	}
	saved, err := s.Read(ctx, name)
	if err != nil {
		return UserPrompt{}, err
	}
	if saved.Content != plan.Content {
		return UserPrompt{}, oss.ErrPreconditionFailed
	}
	return saved, nil
}
