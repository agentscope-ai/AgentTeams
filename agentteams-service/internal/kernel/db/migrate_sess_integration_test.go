package db

import (
	"context"
	"database/sql"
	"os"
	"testing"
)

func TestMigrateWithSessIntegration(t *testing.T) {
	res, ops, sess := os.Getenv("AGENTTEAMS_TEST_RES_DSN"), os.Getenv("AGENTTEAMS_TEST_OPS_DSN"), os.Getenv("AGENTTEAMS_TEST_SESS_DSN")
	if res == "" || ops == "" || sess == "" {
		t.Skip("AGENTTEAMS_TEST_RES_DSN / OPS / SESS not set")
	}
	if err := MigrateAllWithSess(context.Background(), res, ops, "", "", "", sess, "itest-sess", nil); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("mysql", sess)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version string
	if err := db.QueryRow("SELECT version FROM schema_migrations WHERE version='0008'").Scan(&version); err != nil {
		t.Fatal(err)
	}
	var tables int
	if err := db.QueryRow(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name IN ('sessions','session_events','session_handoffs','session_gaps','session_grants','session_blobs','session_outbox','session_deletions')`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 8 {
		t.Fatalf("sess tables = %d, want 8", tables)
	}
}
