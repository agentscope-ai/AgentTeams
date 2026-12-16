package anchors

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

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
	raw, err := migrations.SQL(migrations.OpsSQL, "ops", "0030-pc-anchors.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), string(raw)); err != nil {
		t.Fatal(err)
	}
	// The upsert now writes memory.anchor.upserted into the same mem schema
	// outbox, so the fixture applies the outbox DDL too.
	raw2, err := migrations.SQL(migrations.MemSQL, "mem", "0006-memory-outbox.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), string(raw2)); err != nil {
		t.Fatal(err)
	}
	store := &Store{DB: db, Now: func() time.Time { return time.Unix(1700000000, 0).UTC() }}
	a := Anchor{Type: Project, ID: "itest-" + time.Now().Format("150405.000000"), PCScopeID: "scp_itest_" + time.Now().Format("150405.000000")}
	got, err := store.Upsert(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	defer db.ExecContext(context.Background(), "DELETE FROM pc_anchors WHERE anchor_id=?", a.ID)
	defer db.ExecContext(context.Background(), "DELETE FROM memory_outbox WHERE aggregate_id=?", "project:"+a.ID)
	if got.PCScopeID != a.PCScopeID || got.BackendKind != "powercontext" {
		t.Fatalf("upsert = %+v", got)
	}
	byScope, err := store.ByScope(context.Background(), a.PCScopeID)
	if err != nil || byScope.ID != a.ID {
		t.Fatalf("by scope = %+v, %v", byScope, err)
	}
	// The upsert must have emitted exactly one memory.anchor.upserted outbox
	// row in the same transaction (design §4.4 event list).
	var evType, aggType, aggID, payload string
	err = db.QueryRowContext(context.Background(), `
SELECT event_type, aggregate_type, aggregate_id, payload FROM memory_outbox
WHERE aggregate_id = ? AND event_type = ?`, "project:"+a.ID, EventAnchorUpserted).
		Scan(&evType, &aggType, &aggID, &payload)
	if err != nil {
		t.Fatalf("anchor event row: %v", err)
	}
	if aggType != "anchor" || evType != EventAnchorUpserted {
		t.Fatalf("event row = (%s, %s), want (anchor, %s)", aggType, evType, EventAnchorUpserted)
	}
	var p anchorUpsertedEventPayloadShape
	if err := json.Unmarshal([]byte(payload), &p); err != nil ||
		p.AnchorType != "project" || p.AnchorID != a.ID || p.PCScopeID != a.PCScopeID ||
		p.BackendKind != "powercontext" {
		t.Fatalf("payload = %s (%v)", payload, err)
	}
}
