package meta

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

// TestStoreIntegration exercises the ops-schema platform metadata contract
// against a real MySQL/seekdb instance. It is skipped unless
// AGENTTEAMS_TEST_OPS_DSN points at a disposable `ops` schema; the service's
// own runner owns the DDL in production, so the test applies the embedded
// platform files itself.
func TestStoreIntegration(t *testing.T) {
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
		if migrations.Version(n) < "0030" {
			continue
		}
		raw, err := migrations.SQL(migrations.OpsSQL, "ops", n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, string(raw)); err != nil {
			t.Fatalf("apply %s: %v", n, err)
		}
	}
	store := NewMySQL(db)
	stamp := time.Now().Format("150405.000000")
	anchor := memory.Anchor{Kind: memory.KindProject, ID: "itest-" + stamp}
	t.Cleanup(func() {
		db.ExecContext(ctx, "DELETE FROM memory_outbox WHERE aggregate_id=?", "itest-"+stamp)
		db.ExecContext(ctx, "DELETE FROM knowledge_nodes WHERE anchor_id=?", anchor.ID)
		db.ExecContext(ctx, "DELETE FROM knowledge_edges WHERE anchor_id=?", anchor.ID)
		db.ExecContext(ctx, "DELETE FROM storage_refs WHERE owner_id=?", anchor.ID)
	})
	var seq int64
	err = store.Tx(ctx, func(h TxHandle) error {
		s, err := h.EnqueueEvent(ctx, Event{
			AggregateType: "entry", AggregateID: "itest-" + stamp, Anchor: anchor,
			EventType: "memory.entry.created", Payload: `{}`, CreatedAt: time.Now().UTC(),
		})
		if err != nil {
			return err
		}
		seq = s
		if err := h.UpsertStorageRef(ctx, StorageRef{
			ObjectKey: "itest/" + stamp + ".md", SHA256: "00", SizeBytes: 1,
			OwnerType: "export", OwnerID: anchor.ID, CreatedAt: time.Now().UTC(),
		}); err != nil {
			return err
		}
		if err := h.UpsertKnowledgeNode(ctx, KnowledgeNode{
			Anchor: anchor, NodeID: "itest-node", Kind: "memory", Path: "/itest.md",
			UpdatedAt: time.Now().UTC(),
		}); err != nil {
			return err
		}
		return h.UpsertKnowledgeEdge(ctx, KnowledgeEdge{Anchor: anchor, SrcID: "itest-node", DstID: "itest-node", Kind: "reference"})
	})
	if err != nil {
		t.Fatalf("tx: %v", err)
	}
	if seq <= 0 {
		t.Fatalf("seq = %d", seq)
	}
	nodes, err := store.ListKnowledgeNodes(ctx, anchor)
	if err != nil || len(nodes) != 1 || nodes[0].NodeID != "itest-node" {
		t.Fatalf("nodes = %+v, %v", nodes, err)
	}
	edges, err := store.ListKnowledgeEdges(ctx, anchor)
	if err != nil || len(edges) != 1 {
		t.Fatalf("edges = %+v, %v", edges, err)
	}
	ref, err := store.GetStorageRef(ctx, "itest/"+stamp+".md", "export", anchor.ID)
	if err != nil || ref.SizeBytes != 1 {
		t.Fatalf("storage ref = %+v, %v", ref, err)
	}
	pending, err := store.PendingEvents(ctx, 100)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	found := false
	for _, e := range pending {
		if e.Seq == seq {
			found = true
			if e.Anchor != anchor {
				t.Fatalf("event anchor = %+v, want %+v", e.Anchor, anchor)
			}
		}
	}
	if !found {
		t.Fatalf("seq %d not in pending events (%d rows): %v", seq, len(pending), fmt.Sprint(pending))
	}
}
