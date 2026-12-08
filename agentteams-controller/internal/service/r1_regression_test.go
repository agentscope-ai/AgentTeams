package service

import (
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

// R1 regression: membership updates that do not change the effective
// allowlist must not rewrite the document, and repeated reconciles must
// not bump the public configuration version.
func TestManagerAllowFromUpdatesAreIdempotent(t *testing.T) {
	store := ossfake.NewMemory()
	l := NewManagerConfigStore(ManagerConfigStoreConfig{OSS: store, ManagerName: "manager", MatrixDomain: "test"})
	doc := memberRuntimeConfigDocument{APIVersion: "agentteams.io/v1beta1", Kind: memberRuntimeConfigKind,
		Metadata: memberRuntimeConfigMetadata{Generation: 5}, Member: memberRuntimeConfigMember{RuntimeName: "manager", Runtime: "qwenpaw"},
		Storage: memberRuntimeConfigStorage{MemberPrefix: "agents/manager"}}
	if err := l.PutManagerRuntimeConfig(t.Context(), doc); err != nil {
		t.Fatal(err)
	}

	add := func(id string, want int64) {
		t.Helper()
		if err := l.UpdateManagerGroupAllowFrom(id, true); err != nil {
			t.Fatal(err)
		}
		got, err := WorkerRuntimeConfigGeneration(t.Context(), store, "manager", "qwenpaw")
		if err != nil || got != want {
			t.Fatalf("after add %s: generation = %d, want %d: %v", id, got, want, err)
		}
	}

	add("@a:test", 6)
	add("@b:test", 7)

	// Re-adding members that are already present, and removing members
	// that are absent, must be no-ops: version stable, object bytes stable.
	before, err := store.GetObject(t.Context(), "agents/manager/runtime/runtime.yaml")
	if err != nil {
		t.Fatal(err)
	}
	add("@a:test", 7)
	add("@b:test", 7)
	if err := l.UpdateManagerGroupAllowFrom("@ghost:test", false); err != nil {
		t.Fatal(err)
	}
	after, err := store.GetObject(t.Context(), "agents/manager/runtime/runtime.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("no-op membership update rewrote the document:\nbefore:\n%s\nafter:\n%s", before, after)
	}

	// A real membership change still bumps exactly once.
	if err := l.UpdateManagerGroupAllowFrom("@c:test", true); err != nil {
		t.Fatal(err)
	}
	got, _ := WorkerRuntimeConfigGeneration(t.Context(), store, "manager", "qwenpaw")
	if got != 8 {
		t.Fatalf("real membership change: generation = %d, want 8", got)
	}
}

// R1 regression: re-publishing an unchanged manager document must keep the
// stored object byte-identical (no updatedAt churn, no version bump).
func TestManagerRuntimeRepublishUnchangedIsNoOp(t *testing.T) {
	store := ossfake.NewMemory()
	l := NewManagerConfigStore(ManagerConfigStoreConfig{OSS: store, ManagerName: "manager", MatrixDomain: "test"})
	doc := memberRuntimeConfigDocument{APIVersion: "agentteams.io/v1beta1", Kind: memberRuntimeConfigKind,
		Metadata: memberRuntimeConfigMetadata{Generation: 5}, Member: memberRuntimeConfigMember{RuntimeName: "manager", Runtime: "qwenpaw"},
		Storage: memberRuntimeConfigStorage{MemberPrefix: "agents/manager"}}
	if err := l.PutManagerRuntimeConfig(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	before, err := store.GetObject(t.Context(), "agents/manager/runtime/runtime.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc.Metadata.Generation = 9 // CR generation churn without content change.
	if err := l.PutManagerRuntimeConfig(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	after, err := store.GetObject(t.Context(), "agents/manager/runtime/runtime.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("unchanged re-publish rewrote the document:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	got, _ := WorkerRuntimeConfigGeneration(t.Context(), store, "manager", "qwenpaw")
	if got != 5 {
		t.Fatalf("unchanged re-publish changed version: %d", got)
	}
}
