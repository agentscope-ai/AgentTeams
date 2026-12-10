package agentconfig

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

func TestMergeLegacyUserPrompt(t *testing.T) {
	merged, err := MergeLegacyUserPrompt(LegacyPromptFiles{
		Identity: "I am the backend engineer.",
		Soul:     SoulTemplateStart + "\nmanaged role\n" + SoulTemplateEnd + "\nBe concise.",
		Agents:   "Before\n" + BuiltinStart + "\nmanaged policy\n" + BuiltinEnd + "\nAfter\n<!-- agentteams-team-context-start -->\nmanaged roster\n<!-- agentteams-team-context-end -->",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, wanted := range []string{"I am the backend engineer.", "Be concise.", "Before", "After"} {
		if !strings.Contains(merged, wanted) {
			t.Errorf("missing user text %q: %s", wanted, merged)
		}
	}
	if strings.Contains(merged, "managed ") || strings.Contains(merged, "agentteams-") {
		t.Fatalf("generated text leaked into user prompt: %s", merged)
	}
}

func TestMergeLegacyUserPromptRejectsAmbiguousMigration(t *testing.T) {
	for _, content := range []string{
		BuiltinStart + "\nuser text",
		BuiltinEnd,
		BuiltinStart + "\n" + SoulTemplateStart + "\n" + BuiltinEnd,
	} {
		if _, err := MergeLegacyUserPrompt(LegacyPromptFiles{Agents: content}); !errors.Is(err, ErrInvalidUserPrompt) {
			t.Errorf("ambiguous structure must fail without writing: %q: %v", content, err)
		}
	}
}

func TestMergeLegacyUserPromptPreservesMarkdownExamples(t *testing.T) {
	legacy := "    keep indentation\n\n````markdown\n```text\n" + BuiltinStart + "\nliteral example\n" + BuiltinEnd + "\n```\n````\n"
	got, err := MergeLegacyUserPrompt(LegacyPromptFiles{Agents: legacy})
	if err != nil || got != "## Work instructions\n\n"+legacy {
		t.Fatalf("legacy Markdown was changed: %q (%v)", got, err)
	}
}

func TestUserPromptMigrationStagesAndRetainsLegacyFiles(t *testing.T) {
	t.Run("memory", func(t *testing.T) { exerciseUserPromptMigration(t, ossfake.NewMemory()) })
	if endpoint := os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_S3"); endpoint != "" {
		t.Run("MinIO", func(t *testing.T) {
			bucket := fmt.Sprintf("prompt-migration-%d", time.Now().UnixMilli())
			storage := oss.NewMinIOClient(oss.Config{Endpoint: endpoint, AccessKey: "prompt-fixture", SecretKey: "prompt-fixture-password", Bucket: bucket})
			if err := storage.EnsureBucket(t.Context()); err != nil {
				t.Fatal(err)
			}
			exerciseUserPromptMigration(t, storage)
		})
	}
}

func exerciseUserPromptMigration(t *testing.T, storage oss.StorageClient) {
	t.Helper()
	ctx := t.Context()
	store := UserPromptStore{Storage: storage}
	const original = "User works in London."
	if err := store.Create(ctx, "pilot", original); err != nil {
		t.Fatal(err)
	}
	if err := storage.PutObject(ctx, "agents/pilot/SOUL.md", []byte("Prefer quick feedback.")); err != nil {
		t.Fatal(err)
	}
	inline := LegacyPromptFiles{Agents: original}
	plan, err := store.PreviewLegacyMigration(ctx, "pilot", inline)
	if err != nil || !strings.Contains(plan.Content, "Prefer quick feedback.") {
		t.Fatalf("preview: %+v, %v", plan, err)
	}
	current, err := store.Read(ctx, "pilot")
	if err != nil || current.Content != original {
		t.Fatalf("preview changed the prompt: %+v (%v)", current, err)
	}
	result, err := store.ApplyLegacyMigration(ctx, "pilot", plan.Revision, inline)
	if err != nil || result.Content != plan.Content {
		t.Fatalf("apply: %+v, %v", result, err)
	}
	backup, err := storage.GetObject(ctx, "prompt-migrations/pilot/"+plan.Revision+".json")
	if err != nil || !strings.Contains(string(backup), original) || !strings.Contains(string(backup), "Prefer quick feedback.") {
		t.Fatalf("missing source backup: %q (%v)", backup, err)
	}
	if retry, err := store.ApplyLegacyMigration(ctx, "pilot", plan.Revision, inline); err != nil || retry != result {
		t.Fatalf("retry: %+v, %v", retry, err)
	}
	if err := store.Replace(ctx, "pilot", "User changed the prompt after migrating.", result.ETag); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyLegacyMigration(ctx, "pilot", plan.Revision, inline); !errors.Is(err, oss.ErrPreconditionFailed) {
		t.Fatalf("retry accepted a newer prompt: %v", err)
	}
	if _, err := store.PreviewLegacyMigration(ctx, "pilot", inline); !errors.Is(err, ErrLegacyPromptConflict) {
		t.Fatalf("preview accepted conflicting inline and workspace instructions: %v", err)
	}
	if _, err := storage.GetObject(ctx, "prompt-migrations/pilot/"+plan.Revision+".json"); err != nil {
		t.Fatalf("conflict changed the source backup: %v", err)
	}
	if soul, err := storage.GetObject(ctx, "agents/pilot/SOUL.md"); err != nil || string(soul) != "Prefer quick feedback." {
		t.Fatalf("migration changed the original SOUL.md: %q (%v)", soul, err)
	}
}

func TestUserPromptMigrationRejectsStalePreviewBeforeFirstWrite(t *testing.T) {
	ctx := t.Context()
	storage := ossfake.NewMemory()
	store := UserPromptStore{Storage: storage}
	key := "agents/worker/IDENTITY.md"
	if err := storage.PutObject(ctx, key, []byte("Initial identity")); err != nil {
		t.Fatal(err)
	}
	preview, err := store.PreviewLegacyMigration(ctx, "worker", LegacyPromptFiles{})
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.PutObject(ctx, key, []byte("Concurrent identity")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyLegacyMigration(ctx, "worker", preview.Revision, LegacyPromptFiles{}); !errors.Is(err, oss.ErrPreconditionFailed) {
		t.Fatalf("apply accepted stale sources: %v", err)
	}
	if _, err := store.Read(ctx, "worker"); !os.IsNotExist(err) {
		t.Fatalf("stale preview created a canonical prompt: %v", err)
	}
	if _, err := storage.GetObject(ctx, "prompt-migrations/worker/"+preview.Revision+".json"); !os.IsNotExist(err) {
		t.Fatalf("stale preview wrote a backup: %v", err)
	}
}

func TestUserPromptMigrationRecognizesFoldedLegacySoul(t *testing.T) {
	ctx := t.Context()
	storage := ossfake.NewMemory()
	store := UserPromptStore{Storage: storage}
	inline := LegacyPromptFiles{Identity: "Legacy identity", Soul: "Legacy persona"}
	const key = "agents/hermes/SOUL.md"
	const folded = "Legacy identity\n\nLegacy persona\n"
	if err := storage.PutObject(ctx, key, []byte(folded)); err != nil {
		t.Fatal(err)
	}
	preview, err := store.PreviewLegacyMigration(ctx, "hermes", inline)
	if err != nil || preview.Content != "## Identity\n\nLegacy identity\n\n## Persona and business context\n\nLegacy persona\n" {
		t.Fatalf("folded workspace did not migrate cleanly: %+v (%v)", preview, err)
	}
	if err := storage.PutObject(ctx, key, []byte(folded+"A local persona edit.\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PreviewLegacyMigration(ctx, "hermes", inline); !errors.Is(err, ErrLegacyPromptConflict) {
		t.Fatalf("preview must detect a divergent workspace edit: %v", err)
	}
}
