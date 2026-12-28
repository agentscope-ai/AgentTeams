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
// (41 business tables; the recorded migration count is derived from the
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
	// 41 tables as of this branch: work.project_org_state/groups/items
	// (migration 0063-project-org.sql, per-human workbench project
	// organization) joined the canonical work schema.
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

	// 0065 artifact registry extension: the six added columns, the nullable
	// task_id (project/room-scope rows) and the scope lookup index.
	var registryCols int
	if err := wdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = 'work' AND table_name = 'task_artifacts' AND column_name IN ('scope_kind','scope_id','kind','state','provenance_json','declared_flag')`).Scan(&registryCols); err != nil {
		t.Fatalf("check task_artifacts registry columns: %v", err)
	}
	if registryCols != 6 {
		t.Fatalf("task_artifacts registry columns = %d, want 6", registryCols)
	}
	var taskIDNullable string
	if err := wdb.QueryRowContext(ctx, `SELECT is_nullable FROM information_schema.columns WHERE table_schema = 'work' AND table_name = 'task_artifacts' AND column_name = 'task_id'`).Scan(&taskIDNullable); err != nil {
		t.Fatalf("check task_artifacts.task_id nullability: %v", err)
	}
	if taskIDNullable != "YES" {
		t.Fatalf("task_artifacts.task_id is_nullable = %q, want YES (project/room-scope rows)", taskIDNullable)
	}
	var scopeIndex int
	if err := wdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = 'work' AND table_name = 'task_artifacts' AND index_name = 'idx_task_artifacts_scope'`).Scan(&scopeIndex); err != nil {
		t.Fatalf("check task_artifacts scope index: %v", err)
	}
	if scopeIndex == 0 {
		t.Fatalf("task_artifacts scope index missing")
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

	// 0065 crash window: the ALTER committed but the bookkeeping row was
	// lost. Re-applying must hit the tolerated duplicate-column error, run
	// the idempotent scope_id backfill again and restore the ledger row.
	if _, err := wdb.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = '0065'"); err != nil {
		t.Fatalf("delete 0065 record: %v", err)
	}
	if err := db.MigrateAll(ctx, resDSN, opsDSN, workDSN, "", "it-work", lg); err != nil {
		t.Fatalf("re-apply 0065 after lost record: %v", err)
	}
	var restored int
	if err := wdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations WHERE version = '0065'").Scan(&restored); err != nil || restored != 1 {
		t.Fatalf("0065 record after re-apply = %d err=%v, want 1", restored, err)
	}
}
