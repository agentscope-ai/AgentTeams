package db

import (
	"context"
	"database/sql"
	"os"
	"testing"

	_ "github.com/go-sql-driver/mysql"
)

func TestMigrateWithMemIntegration(t *testing.T) {
	res, ops, mem := os.Getenv("AGENTTEAMS_TEST_RES_DSN"), os.Getenv("AGENTTEAMS_TEST_OPS_DSN"), os.Getenv("AGENTTEAMS_TEST_MEM_DSN")
	if res == "" || ops == "" || mem == "" {
		t.Skip("test DSNs not set")
	}
	if err := MigrateWithMem(context.Background(), res, ops, mem, "itest", nil); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("mysql", mem)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version string
	if err := db.QueryRow("SELECT version FROM schema_migrations WHERE version='0001'").Scan(&version); err != nil {
		t.Fatal(err)
	}
}
