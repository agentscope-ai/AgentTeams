package anchors

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

func TestStoreIntegration(t *testing.T) {
	dsn := os.Getenv("AGENTTEAMS_TEST_MEM_DSN")
	if dsn == "" {
		t.Skip("AGENTTEAMS_TEST_MEM_DSN not set")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	raw, err := migrations.SQL(migrations.MemSQL, "mem", "0001-pc-anchors.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), string(raw)); err != nil {
		t.Fatal(err)
	}
	store := &Store{DB: db, Now: func() time.Time { return time.Unix(1700000000, 0).UTC() }}
	a := Anchor{Type: Project, ID: "itest-" + time.Now().Format("150405.000000"), PCScopeID: "scp_itest_" + time.Now().Format("150405.000000")}
	got, err := store.Upsert(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	defer db.ExecContext(context.Background(), "DELETE FROM pc_anchors WHERE anchor_id=?", a.ID)
	if got.PCScopeID != a.PCScopeID || got.BackendKind != "powercontext" {
		t.Fatalf("upsert = %+v", got)
	}
	byScope, err := store.ByScope(context.Background(), a.PCScopeID)
	if err != nil || byScope.ID != a.ID {
		t.Fatalf("by scope = %+v, %v", byScope, err)
	}
}
