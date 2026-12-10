package agentconfig

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

func TestUserPromptStoreConcurrentAgentAndConsoleEdits(t *testing.T) {
	ctx := context.Background()
	mem := ossfake.NewMemory()
	store := UserPromptStore{Storage: mem}
	if err := store.Create(ctx, "worker-a", "# Identity\nI help users.\n"); err != nil {
		t.Fatal(err)
	}
	first, err := store.Read(ctx, "worker-a")
	if err != nil || first.ETag == "" || first.Content != "# Identity\nI help users.\n" {
		t.Fatalf("initial snapshot: %+v, %v", first, err)
	}
	if err := store.Create(ctx, "worker-a", "obsolete default"); !errors.Is(err, oss.ErrPreconditionFailed) {
		t.Fatalf("seed must not overwrite: %v", err)
	}
	if err := store.Replace(ctx, "worker-a", "updated by Worker", first.ETag); err != nil {
		t.Fatal(err)
	}
	if err := store.Replace(ctx, "worker-a", "stale console edit", first.ETag); !errors.Is(err, oss.ErrPreconditionFailed) {
		t.Fatalf("stale edit must fail: %v", err)
	}
	current, err := store.Read(ctx, "worker-a")
	if err != nil || current.Content != "updated by Worker" || current.ETag == first.ETag {
		t.Fatalf("final snapshot: %+v, %v", current, err)
	}
	if err := store.Replace(ctx, "worker-a", "", current.ETag); err != nil {
		t.Fatal(err)
	}
	final, err := store.Read(ctx, "worker-a")
	if err != nil || final.Content != "" || final.ETag == "" {
		t.Fatalf("empty prompt is a valid saved value: %+v, %v", final, err)
	}
}

func TestUserPromptStoreRejectsInvalidTargetsAndBlindWrites(t *testing.T) {
	ctx := context.Background()
	mem := ossfake.NewMemory()
	store := UserPromptStore{Storage: mem}
	for _, name := range []string{"", "../manager", "worker/other", "a.b"} {
		if err := store.Create(ctx, name, "content"); !errors.Is(err, ErrInvalidUserPrompt) {
			t.Errorf("invalid name %q: %v", name, err)
		}
	}
	if err := store.Create(ctx, "worker-a", strings.Repeat("x", MaxUserPromptBytes+1)); !errors.Is(err, ErrInvalidUserPrompt) {
		t.Fatalf("oversized content: %v", err)
	}
	if err := store.Create(ctx, "worker-a", "\xff"); !errors.Is(err, ErrInvalidUserPrompt) {
		t.Fatalf("invalid UTF-8: %v", err)
	}
	if err := store.Create(ctx, "worker-a", "original"); err != nil {
		t.Fatal(err)
	}
	for _, etag := range []string{"", "*"} {
		if err := store.Replace(ctx, "worker-a", "unsafe", etag); !errors.Is(err, ErrInvalidUserPrompt) {
			t.Errorf("invalid ETag %q: %v", etag, err)
		}
	}
	current, err := store.Read(ctx, "worker-a")
	if err != nil {
		t.Fatal(err)
	}
	mem.StrictUnsupported.Store(true)
	if err := store.Replace(ctx, "worker-a", "unsafe", current.ETag); !errors.Is(err, oss.ErrConditionalUnsupported) {
		t.Fatalf("must not fall back to blind write: %v", err)
	}
	current, err = store.Read(ctx, "worker-a")
	if err != nil || current.Content != "original" {
		t.Fatalf("store changed on failure: %+v, %v", current, err)
	}
}
