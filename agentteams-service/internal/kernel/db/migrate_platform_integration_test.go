package db

import (
	"context"
	"database/sql"
	"os"
	"testing"

	_ "github.com/go-sql-driver/mysql"
)

// TestMigratePlatformTablesIntegration proves the D127 split at the migration
// layer: the kernel runner migrates res/ops only, and the platform memory
// metadata (0030..0037) lands in ops. The mem schema is PowerContext's own
// Alembic database and is never opened or migrated by the service.
func TestMigratePlatformTablesIntegration(t *testing.T) {
	res, ops := os.Getenv("AGENTTEAMS_TEST_RES_DSN"), os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if res == "" || ops == "" {
		t.Skip("test DSNs not set")
	}
	if err := MigrateAll(context.Background(), res, ops, "", "", "itest", nil); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("mysql", ops)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version string
	if err := db.QueryRow("SELECT version FROM schema_migrations WHERE version='0030'").Scan(&version); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"pc_anchors", "memory_outbox", "knowledge_nodes", "storage_refs"} {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name=?", table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("ops table %s not migrated", table)
		}
	}
}
