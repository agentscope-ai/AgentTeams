package gateway

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/meta"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

// TestExportGCIntegration is the real-DB gate for the GC worker's
// reference-count path (skipped without AGENTTEAMS_TEST_OPS_DSN): real
// storage_refs rows through the meta store, the fake object store at the
// wire seam. Sweep must delete exactly the zero-ref old object, keep the
// referenced one, and the store's own RefCountForObjectKey must agree
// (2 distinct owners for the referenced key = COUNT of 2).
func TestExportGCIntegration(t *testing.T) {
	dsn := os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if dsn == "" {
		t.Skip("AGENTTEAMS_TEST_OPS_DSN not set")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	names, err := migrations.SQLFiles(migrations.OpsSQL, "ops")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		raw, err := migrations.SQL(migrations.OpsSQL, "ops", n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, string(raw)); err != nil {
			t.Fatalf("apply %s: %v", n, err)
		}
	}

	store := meta.NewMySQL(db)
	now := time.Now().UTC()
	stamp := now.Format("150405.000000")
	referencedKey := "memory-exports/human/gc-itest-" + stamp + "/referenced.json"
	orphanKey := "memory-exports/human/gc-itest-" + stamp + "/orphan.json"

	// The referenced object gets TWO distinct owner rows (the PK
	// (object_key, owner_type, owner_id) makes each row one distinct
	// owner): the refcount is 2, not 1.
	for _, owner := range []struct{ typ, id string }{
		{"export", "job-itest-1"},
		{"export", "job-itest-2"},
	} {
		if err := store.UpsertStorageRef(ctx, meta.StorageRef{
			ObjectKey: referencedKey, SHA256: "ab12", SizeBytes: 1,
			OwnerType: owner.typ, OwnerID: owner.id, CreatedAt: now,
		}); err != nil {
			t.Fatalf("upsert ref (%s %s): %v", owner.typ, owner.id, err)
		}
	}
	t.Cleanup(func() {
		_ = store.DeleteStorageRef(ctx, referencedKey, "export", "job-itest-1")
		_ = store.DeleteStorageRef(ctx, referencedKey, "export", "job-itest-2")
	})

	objStore := &fakeGCStore{objects: []GCObject{
		{Key: referencedKey, LastModified: now.Add(-time.Hour)},
		{Key: orphanKey, LastModified: now.Add(-time.Hour)},
	}}
	w := NewGCWorker(store, objStore)
	w.Now = func() time.Time { return now }

	res, err := w.Sweep(ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(res.Deleted) != 1 || res.Deleted[0] != orphanKey {
		t.Fatalf("deleted = %v, want [%s]", res.Deleted, orphanKey)
	}
	if len(objStore.deleted) != 1 || objStore.deleted[0] != orphanKey {
		t.Fatalf("store.deleted = %v", objStore.deleted)
	}
	if res.Kept != 1 {
		t.Fatalf("kept = %d, want 1", res.Kept)
	}

	// Cross-check through the store's own accessor.
	n, err := store.RefCountForObjectKey(ctx, referencedKey)
	if err != nil {
		t.Fatalf("count referenced: %v", err)
	}
	if n != 2 {
		t.Fatalf("referenced refcount = %d, want 2", n)
	}
	n, err = store.RefCountForObjectKey(ctx, orphanKey)
	if err != nil {
		t.Fatalf("count orphan: %v", err)
	}
	if n != 0 {
		t.Fatalf("orphan refcount = %d, want 0", n)
	}
}
