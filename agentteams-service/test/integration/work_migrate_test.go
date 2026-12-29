//go:build integration

package integration

import (
	"context"
	"io"
	"os"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	klog "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/log"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
	gomysql "github.com/go-sql-driver/mysql"
)

// TestMigrateWorkSchema applies the task module's work schema migrations
// (36 business tables; the recorded migration count is derived from the
// embedded work/*.sql set) against a real database, checks the table set, the
// generated key column and that a second run is a no-op.
func TestMigrateWorkSchema(t *testing.T) {
	resDSN, opsDSN := os.Getenv("AGENTTEAMS_TEST_RES_DSN"), os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if resDSN == "" || opsDSN == "" {
		t.Skip("integration: AGENTTEAMS_TEST_RES_DSN / AGENTTEAMS_TEST_OPS_DSN not set")
	}
	ctx := context.Background()
	lg, err := klog.New("error", io.Discard)
	if err != nil {
		t.Fatalf("logger: %v", err)
	}

	// The installer pre-creates schemas; the test recreates work so a DDL
	// change is picked up (integration databases are throwaway).
	res, err := db.Open(ctx, resDSN)
	if err != nil {
		t.Fatalf("open res: %v", err)
	}
	defer res.Close()
	if _, err := res.ExecContext(ctx, "DROP DATABASE IF EXISTS work"); err != nil {
		t.Fatalf("drop work schema: %v", err)
	}
	if _, err := res.ExecContext(ctx, "CREATE DATABASE work"); err != nil {
		t.Fatalf("create work schema: %v", err)
	}

	workDSN := os.Getenv("AGENTTEAMS_TEST_WORK_DSN")
	if workDSN == "" {
		cfg, err := gomysql.ParseDSN(opsDSN)
		if err != nil {
			t.Fatalf("parse ops dsn: %v", err)
		}
		cfg.DBName = "work"
		workDSN = cfg.FormatDSN()
	}

	for run := 0; run < 2; run++ {
		if err := db.MigrateAll(ctx, resDSN, opsDSN, workDSN, "", "it-work", lg); err != nil {
			t.Fatalf("migrate run %d: %v", run, err)
		}
	}

	wdb, err := db.Open(ctx, workDSN)
	if err != nil {
		t.Fatalf("open work: %v", err)
	}
	defer wdb.Close()

	rows, err := wdb.QueryContext(ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema = 'work' AND table_name <> 'schema_migrations' ORDER BY table_name`)
	if err != nil {
		t.Fatalf("list work tables: %v", err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table: %v", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate tables: %v", err)
	}
	// 41 tables as of this branch: 38 + project_org_state/_groups/_items,
	// added by migration 0063-project-org.sql (live work baseline 0063–0067
	// is carried here so the chain matches the deployed schema; persist is 0068).
	if len(tables) != 41 {
		t.Fatalf("work tables = %d, want 41: %v", len(tables), tables)
	}

	var generated int
	if err := wdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = 'work' AND table_name = 'projects' AND column_name = 'owner_team_key' AND extra LIKE '%GENERATED%'`).Scan(&generated); err != nil {
		t.Fatalf("check generated column: %v", err)
	}
	if generated != 1 {
		t.Fatalf("projects.owner_team_key generated column missing")
	}

	var recorded int
	if err := wdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&recorded); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	// Derive the expected count from the embedded work migrations so adding a
	// migration never leaves this assertion stale (it did at 0040/0041).
	want, err := migrations.SQLFiles(migrations.WorkSQL, "work")
	if err != nil {
		t.Fatalf("list work migrations: %v", err)
	}
	if recorded != len(want) {
		t.Fatalf("schema_migrations rows = %d, want %d", recorded, len(want))
	}
}
