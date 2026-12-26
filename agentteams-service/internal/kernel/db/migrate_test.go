package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fixedNow pins Runner.Now so lease timestamps are deterministic.
var fixedNow = time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)

// fixedNowFn returns fixedNow for Runner.Now.
func fixedNowFn() time.Time { return fixedNow }

// migrationFile is the frozen naming rule: NNNN-<slug>.sql.
var migrationFile = regexp.MustCompile(`^\d{4}-.+\.sql$`)

// Exact lease/bookkeeping statements pinned from migrate.go (a contract
// change in the runner breaks these tests on purpose).
const (
	leaseTableSQL   = "CREATE TABLE IF NOT EXISTS upgrade_leases"
	insertLeaseSQL  = "INSERT INTO upgrade_leases (scope, holder_id, lease_until, version, updated_at) VALUES (?, ?, ?, 1, ?)"
	readLeaseSQL    = "SELECT lease_until, version FROM upgrade_leases WHERE scope = ?"
	stealLeaseSQL   = "UPDATE upgrade_leases SET holder_id = ?, lease_until = ?, version = version + 1, updated_at = ? WHERE scope = ? AND version = ?"
	releaseLeaseSQL = "DELETE FROM upgrade_leases WHERE scope = ? AND holder_id = ? AND version = ?"
	appliedSQL      = "SELECT version, filename, checksum_sha256 FROM schema_migrations"
	recordSQL       = "INSERT INTO schema_migrations (version, filename, checksum_sha256, applied_at) VALUES (?, ?, ?, ?)"
)

// ledgerRowColumns matches the runner's applied-version read.
var ledgerRowColumns = []string{"version", "filename", "checksum_sha256"}

// fileChecksum returns the sha256 of one embedded migration file — the
// value the runner records when it applies the file.
func fileChecksum(fsys embed.FS, schema, file string) string {
	data, err := migrations.SQL(fsys, schema, file)
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func mustFiles(fsys embed.FS, schema string) []string {
	files, err := migrations.SQLFiles(fsys, schema)
	if err != nil {
		panic(err)
	}
	return files
}

// allAppliedRows returns one ledger row per embedded file with the correct
// checksum: the steady state of a schema after a full first boot.
func allAppliedRows(fsys embed.FS, schema string) *sqlmock.Rows {
	files, err := migrations.SQLFiles(fsys, schema)
	if err != nil {
		panic(err)
	}
	rows := sqlmock.NewRows(ledgerRowColumns)
	for _, f := range files {
		rows.AddRow(migrations.Version(f), f, fileChecksum(fsys, schema, f))
	}
	return rows
}

// dupFieldErr is the ER_DUP_FIELDNAME the runner tolerates when the
// checksum column already exists (fresh tables carry it from the DDL).
func dupFieldErr() error {
	return &mysql.MySQLError{Number: mysqlErrDupField, Message: "Duplicate column name 'checksum_sha256'"}
}

// resObjects is the frozen res file set in apply order (object names).
// R3 native ExternalAgent adds 0066-external-agents.sql (res.external_agents);
// the number leaves 0065 to the parallel artifact-registry slice.
var resObjects = []string{"workers", "teams", "project_teams", "project_members", "VIEW:project_acl", "project_acl_audit", "project_rooms", "team_rooms", "team_projections", "team_deletions", "worker_memberships", "humans", "human_deletions", "human_teams", "human_workers", "ALTER:project_rooms", "managers", "ALTER:workers", "model_access_tables", "resource_creators", "ALTER:workers", "external_agents", "ALTER:workers"}

// applyCycles scripts one begin/exec/record/commit per object (the apply
// loop's statement shape). A "VIEW:<name>" entry expects CREATE OR REPLACE
// VIEW instead of CREATE TABLE.
func applyCycles(mock sqlmock.Sqlmock, objects ...string) {
	for _, obj := range objects {
		stmt := `(?i)CREATE TABLE IF NOT EXISTS ` + regexp.QuoteMeta(obj)
		if strings.HasPrefix(obj, "VIEW:") {
			stmt = `(?i)CREATE OR REPLACE VIEW ` + regexp.QuoteMeta(strings.TrimPrefix(obj, "VIEW:"))
		}
		if strings.HasPrefix(obj, "ALTER:") {
			stmt = `(?i)ALTER TABLE ` + regexp.QuoteMeta(strings.TrimPrefix(obj, "ALTER:"))
		}
		mock.ExpectBegin()
		mock.ExpectExec(stmt).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(regexp.QuoteMeta(recordSQL)).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
	}
}

// freshNamespace scripts a not-yet-migrated schema: bookkeeping table,
// tolerated duplicate-column ALTER, empty version read, then one
// transaction per frozen file.
func freshNamespace(mock sqlmock.Sqlmock, objects ...string) {
	mock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS schema_migrations`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(bookkeepingUpgradeDDL)).
		WillReturnError(dupFieldErr())
	mock.ExpectQuery(regexp.QuoteMeta(appliedSQL)).
		WillReturnRows(sqlmock.NewRows(ledgerRowColumns))
	applyCycles(mock, objects...)
}

func TestMigrationsEmbedded(t *testing.T) {
	res, err := migrations.SQLFiles(migrations.ResSQL, "res")
	if err != nil {
		t.Fatalf("SQLFiles res: %v", err)
	}
	ops, err := migrations.SQLFiles(migrations.OpsSQL, "ops")
	if err != nil {
		t.Fatalf("SQLFiles ops: %v", err)
	}
	for _, ns := range [][]string{res, ops} {
		for _, f := range ns {
			if !migrationFile.MatchString(f) {
				t.Errorf("file %q does not match NNNN-<slug>.sql", f)
			}
		}
		for i := 1; i < len(ns); i++ {
			if !(ns[i-1] < ns[i]) {
				t.Errorf("files not in apply order: %v", ns)
			}
		}
	}
	wantRes := []string{
		"0001-workers.sql",
		"0002-teams.sql",
		"0003-project-teams.sql",
		"0004-project-members.sql",
		"0005-project-acl-view.sql",
		"0006-project-acl-audit.sql",
		"0007-project-rooms.sql",
		"0008-team-rooms.sql",
		"0009-team-projections.sql",
		"0010-team-deletions.sql",
		"0011-worker-memberships.sql",
		"0012-humans.sql",
		"0013-human-deletions.sql",
		"0014-human-teams.sql",
		"0015-human-workers.sql",
		"0016-project-room-validity.sql",
		"0017-managers.sql",
		"0018-worker-write-fields.sql",
		"0019-model-access-tables.sql",
		"0020-resource-creators.sql",
		"0021-worker-skill-warnings.sql",
		"0066-external-agents.sql",
		"0067-worker-uid.sql",
	}
	if len(res) != len(wantRes) {
		t.Fatalf("res files = %v, want %v", res, wantRes)
	}
	for i := range wantRes {
		if res[i] != wantRes[i] {
			t.Errorf("res[%d] = %q, want %q", i, res[i], wantRes[i])
		}
	}
	if len(ops) != 22 {
		t.Errorf("ops files = %v, want 22", ops)
	}

	if _, err := migrations.SQL(migrations.ResSQL, "res", "0001-workers.sql"); err != nil {
		t.Errorf("migrations.SQL: %v", err)
	}
	if v := migrations.Version("0001-workers.sql"); v != "0001" {
		t.Errorf("Version(0001-workers.sql) = %q, want 0001", v)
	}
	if _, err := migrations.SQLFiles(migrations.ResSQL, "nope"); err == nil {
		t.Error("SQLFiles(unknown schema): want error, got nil")
	}

	if _, err := migrations.ResSQL.Open("0001_bootstrap.sql"); err == nil {
		t.Error("0001_bootstrap.sql must not be embedded in res")
	}
	if _, err := migrations.OpsSQL.Open("0001_bootstrap.sql"); err == nil {
		t.Error("0001_bootstrap.sql must not be embedded in ops")
	}
}

func freshOpsNamespace(mock sqlmock.Sqlmock) {
	freshNamespace(mock, "outbox", "audit_events", "idempotency_keys", "upgrade_leases")
	mock.ExpectBegin()
	mock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS module_versions`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(recordSQL)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec("(?i)ALTER TABLE idempotency_keys").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(recordSQL)).
		WillReturnResult(sqlmock.NewResult(5, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS runtime_leases`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(recordSQL)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS notification_routes`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(recordSQL)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS notification_deliveries`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(recordSQL)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec(`(?i)ALTER TABLE idempotency_keys`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(recordSQL)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS module_outbox`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(recordSQL)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	// D127 platform memory/knowledge metadata moved from mem to ops.
	applyCycles(mock, "pc_anchors", "memory_promotions", "memory_exports", "knowledge_nodes",
		"knowledge_edges", "memory_outbox", "storage_refs", "memory_export_jobs")
	// 0038-memory-idempotency adds the W1 create-idempotency table.
	applyCycles(mock, "memory_idempotency")
	// 0039-model-catalog.sql has three CREATE TABLE statements in one file:
	// the runner applies them sequentially in one transaction.
	mock.ExpectBegin()
	mock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS model_template_catalog`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS model_template`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS model_catalog`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(recordSQL)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	// 0040-reme-agent-config adds the per-agent ReMe manager config table
	// (the number leaves 0039 to the open model-catalog PR).
	applyCycles(mock, "reme_agent_config")
}

func newTestRunner(resDB, opsDB *sql.DB) *Runner {
	return &Runner{Res: resDB, Ops: opsDB, Holder: "test-holder", Now: fixedNowFn, Log: testLogger()}
}

// TestMigrateFresh runs the full first-boot flow on two empty schemas.
func TestMigrateFresh(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer resDB.Close()
	opsDB, opsMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer opsDB.Close()

	// ops: ensure lease table, acquire via INSERT (free → version 1),
	// apply the five frozen files, release the lease.
	opsMock.ExpectExec(`(?i)` + regexp.QuoteMeta(leaseTableSQL)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	opsMock.ExpectExec(regexp.QuoteMeta(insertLeaseSQL)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	freshOpsNamespace(opsMock)
	opsMock.ExpectExec(regexp.QuoteMeta(releaseLeaseSQL)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	// res: apply the frozen files in lexical order.
	freshNamespace(resMock, resObjects...)

	if err := newTestRunner(resDB, opsDB).Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Errorf("res expectations: %v", err)
	}
	if err := opsMock.ExpectationsWereMet(); err != nil {
		t.Errorf("ops expectations: %v", err)
	}
}

// TestMigrateIdempotent: a fully migrated schema re-applies nothing.
func TestMigrateIdempotent(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer resDB.Close()
	opsDB, opsMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer opsDB.Close()

	opsMock.ExpectExec(`(?i)` + regexp.QuoteMeta(leaseTableSQL)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	opsMock.ExpectExec(regexp.QuoteMeta(insertLeaseSQL)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// Both ledgers are fully recorded with correct checksums: a re-run
	// verifies every file and applies nothing.
	opsMock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS schema_migrations`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	opsMock.ExpectExec(regexp.QuoteMeta(bookkeepingUpgradeDDL)).
		WillReturnError(dupFieldErr())
	opsMock.ExpectQuery(regexp.QuoteMeta(appliedSQL)).
		WillReturnRows(allAppliedRows(migrations.OpsSQL, "ops"))
	opsMock.ExpectExec(regexp.QuoteMeta(releaseLeaseSQL)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	resMock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS schema_migrations`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	resMock.ExpectExec(regexp.QuoteMeta(bookkeepingUpgradeDDL)).
		WillReturnError(dupFieldErr())
	resMock.ExpectQuery(regexp.QuoteMeta(appliedSQL)).
		WillReturnRows(allAppliedRows(migrations.ResSQL, "res"))

	if err := newTestRunner(resDB, opsDB).Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	// ExpectationsWereMet also proves no DDL ran beyond the scripted set.
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Errorf("res expectations: %v", err)
	}
	if err := opsMock.ExpectationsWereMet(); err != nil {
		t.Errorf("ops expectations: %v", err)
	}
}

func duplicateLeaseError() error {
	return &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'kernel:upgrade' for key 'upgrade_leases.PRIMARY'"}
}

// TestMigrateLeaseHeld: a live lease held by another instance blocks.
func TestMigrateLeaseHeld(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer resDB.Close()
	opsDB, opsMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer opsDB.Close()

	opsMock.ExpectExec(`(?i)` + regexp.QuoteMeta(leaseTableSQL)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	opsMock.ExpectExec(regexp.QuoteMeta(insertLeaseSQL)).
		WillReturnError(duplicateLeaseError())
	// The lease is still live (until > now): no steal, no release.
	opsMock.ExpectQuery(regexp.QuoteMeta(readLeaseSQL)).
		WillReturnRows(sqlmock.NewRows([]string{"lease_until", "version"}).
			AddRow(fixedNow.Add(20*time.Second), int64(3)))

	err = newTestRunner(resDB, opsDB).Migrate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "another instance is upgrading") {
		t.Fatalf("Migrate with live lease = %v, want 'another instance is upgrading'", err)
	}
	if err := opsMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("ops expectations: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res must be untouched: %v", err)
	}
}

// TestMigrateStealExpiredLease: an expired lease is stolen under the
// optimistic version check and migration proceeds on version+1.
func TestMigrateStealExpiredLease(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer resDB.Close()
	opsDB, opsMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer opsDB.Close()

	opsMock.ExpectExec(`(?i)` + regexp.QuoteMeta(leaseTableSQL)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	opsMock.ExpectExec(regexp.QuoteMeta(insertLeaseSQL)).
		WillReturnError(duplicateLeaseError())
	opsMock.ExpectQuery(regexp.QuoteMeta(readLeaseSQL)).
		WillReturnRows(sqlmock.NewRows([]string{"lease_until", "version"}).
			AddRow(fixedNow.Add(-time.Second), int64(3)))
	opsMock.ExpectExec(regexp.QuoteMeta(stealLeaseSQL)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	freshOpsNamespace(opsMock)
	opsMock.ExpectExec(regexp.QuoteMeta(releaseLeaseSQL)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	freshNamespace(resMock, resObjects...)

	if err := newTestRunner(resDB, opsDB).Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Errorf("res expectations: %v", err)
	}
	if err := opsMock.ExpectationsWereMet(); err != nil {
		t.Errorf("ops expectations: %v", err)
	}
}

// TestMigrateLostLeaseRace: the steal UPDATE matched 0 rows (a third
// instance won the race) → fail instead of migrating concurrently.
func TestMigrateLostLeaseRace(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer resDB.Close()
	opsDB, opsMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer opsDB.Close()

	opsMock.ExpectExec(`(?i)` + regexp.QuoteMeta(leaseTableSQL)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	opsMock.ExpectExec(regexp.QuoteMeta(insertLeaseSQL)).
		WillReturnError(duplicateLeaseError())
	opsMock.ExpectQuery(regexp.QuoteMeta(readLeaseSQL)).
		WillReturnRows(sqlmock.NewRows([]string{"lease_until", "version"}).
			AddRow(fixedNow.Add(-time.Second), int64(3)))
	opsMock.ExpectExec(regexp.QuoteMeta(stealLeaseSQL)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	err = newTestRunner(resDB, opsDB).Migrate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "lost lease race") {
		t.Fatalf("Migrate with lost steal = %v, want 'lost lease race'", err)
	}
	if err := opsMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("ops expectations: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res must be untouched: %v", err)
	}
}

// TestMigrateCrashWindowDupField simulates the crash window in the package
// doc: 0024's ALTER auto-committed, then the process died before the
// version row was recorded. The re-applied ALTER fails with
// ER_DUP_FIELDNAME; the runner must record the version and boot.
func TestMigrateCrashWindowDupField(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer resDB.Close()
	opsDB, opsMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer opsDB.Close()

	// ops: lease table, free-lease acquire, bookkeeping DDL.
	opsMock.ExpectExec(`(?i)` + regexp.QuoteMeta(leaseTableSQL)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	opsMock.ExpectExec(regexp.QuoteMeta(insertLeaseSQL)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	opsMock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS schema_migrations`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	opsMock.ExpectExec(regexp.QuoteMeta(bookkeepingUpgradeDDL)).
		WillReturnError(dupFieldErr())
	// 0001-0005, 0025-0027 are already recorded with checksums; 0024, 0028
	// and 0029 are missing.
	skip := map[string]bool{"0024": true, "0028": true, "0029": true}
	rows := sqlmock.NewRows(ledgerRowColumns)
	for _, f := range mustFiles(migrations.OpsSQL, "ops") {
		if skip[migrations.Version(f)] {
			continue
		}
		rows.AddRow(migrations.Version(f), f, fileChecksum(migrations.OpsSQL, "ops", f))
	}
	opsMock.ExpectQuery(regexp.QuoteMeta(appliedSQL)).WillReturnRows(rows)
	// 0024 re-applies and hits the duplicate-column error.
	opsMock.ExpectBegin()
	opsMock.ExpectExec(`(?i)ALTER TABLE idempotency_keys`).
		WillReturnError(&mysql.MySQLError{Number: mysqlErrDupField, Message: "Duplicate column name"})
	opsMock.ExpectExec(regexp.QuoteMeta(recordSQL)).
		WillReturnResult(sqlmock.NewResult(5, 1))
	opsMock.ExpectCommit()
	// 0028 is also unrecorded: it applies cleanly.
	opsMock.ExpectBegin()
	opsMock.ExpectExec(`(?i)ALTER TABLE idempotency_keys`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	opsMock.ExpectExec(regexp.QuoteMeta(recordSQL)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	opsMock.ExpectCommit()
	// 0029 is unrecorded too: the generic module outbox table.
	opsMock.ExpectBegin()
	opsMock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS module_outbox`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	opsMock.ExpectExec(regexp.QuoteMeta(recordSQL)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	opsMock.ExpectCommit()
	opsMock.ExpectExec(regexp.QuoteMeta(releaseLeaseSQL)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	// res: untouched, applies the full R2 schema slice (17 files).
	freshNamespace(resMock, resObjects...)

	if err := newTestRunner(resDB, opsDB).Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Errorf("res expectations: %v", err)
	}
	if err := opsMock.ExpectationsWereMet(); err != nil {
		t.Errorf("ops expectations: %v", err)
	}
}

// resBookkeepingFresh scripts the per-schema bookkeeping preamble for direct
// applySchema tests: fresh table plus the tolerated duplicate-column ALTER.
func resBookkeepingFresh(mock sqlmock.Sqlmock) {
	mock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS schema_migrations`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(bookkeepingUpgradeDDL)).
		WillReturnError(dupFieldErr())
}

func newResOnlyRunner(resDB *sql.DB) *Runner {
	return &Runner{Res: resDB, Holder: "test-holder", Now: fixedNowFn, Log: testLogger()}
}

// TestApplySchemaChecksumBackfill: legacy ledger rows without checksums are
// backfilled in place from the embed (one UPDATE per row), then verification
// passes and nothing else runs.
func TestApplySchemaChecksumBackfill(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer resDB.Close()

	resBookkeepingFresh(resMock)
	rows := sqlmock.NewRows(ledgerRowColumns)
	for _, f := range mustFiles(migrations.ResSQL, "res") {
		rows.AddRow(migrations.Version(f), f, nil)
	}
	resMock.ExpectQuery(regexp.QuoteMeta(appliedSQL)).WillReturnRows(rows)
	for _, f := range mustFiles(migrations.ResSQL, "res") {
		resMock.ExpectExec(regexp.QuoteMeta(backfillChecksumSQL)).
			WithArgs(fileChecksum(migrations.ResSQL, "res", f), migrations.Version(f)).
			WillReturnResult(sqlmock.NewResult(0, 1))
	}

	if err := newResOnlyRunner(resDB).applySchema(context.Background(), "res", resDB, migrations.ResSQL); err != nil {
		t.Fatalf("applySchema: %v", err)
	}
	// Every row was backfilled and no DDL ran: expectations met exactly.
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Errorf("res expectations: %v", err)
	}
}

// TestApplySchemaChecksumDrift: a recorded checksum that no longer matches
// the embedded bytes fails closed before any DDL or backfill runs.
func TestApplySchemaChecksumDrift(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer resDB.Close()

	resBookkeepingFresh(resMock)
	rows := sqlmock.NewRows(ledgerRowColumns)
	for _, f := range mustFiles(migrations.ResSQL, "res") {
		cs := fileChecksum(migrations.ResSQL, "res", f)
		if migrations.Version(f) == "0003" {
			cs = strings.Repeat("0", 64) // corrupted ledger
		}
		rows.AddRow(migrations.Version(f), f, cs)
	}
	resMock.ExpectQuery(regexp.QuoteMeta(appliedSQL)).WillReturnRows(rows)

	err = newResOnlyRunner(resDB).applySchema(context.Background(), "res", resDB, migrations.ResSQL)
	if err == nil || !strings.Contains(err.Error(), "checksum drift") {
		t.Fatalf("applySchema with corrupted checksum = %v, want 'checksum drift'", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Errorf("res expectations: %v", err)
	}
}

// TestApplySchemaChecksumMissingFile: a ledger row whose file left the
// embed set while still carrying a checksum fails closed (frozen
// migrations must not be deleted or renamed).
func TestApplySchemaChecksumMissingFile(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer resDB.Close()

	resBookkeepingFresh(resMock)
	rows := sqlmock.NewRows(ledgerRowColumns)
	for _, f := range mustFiles(migrations.ResSQL, "res") {
		rows.AddRow(migrations.Version(f), f, fileChecksum(migrations.ResSQL, "res", f))
	}
	rows.AddRow("9999", "9999-gone.sql", strings.Repeat("f", 64))
	resMock.ExpectQuery(regexp.QuoteMeta(appliedSQL)).WillReturnRows(rows)

	err = newResOnlyRunner(resDB).applySchema(context.Background(), "res", resDB, migrations.ResSQL)
	if err == nil || !strings.Contains(err.Error(), "no longer embedded") {
		t.Fatalf("applySchema with deleted file = %v, want 'no longer embedded'", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Errorf("res expectations: %v", err)
	}
}

// TestApplySchemaLegacyMissingFileRow: a checksum-less row whose file left
// the embed set cannot be verified; it warns and boots (manual ledger rows,
// e.g. integration-test fixtures).
func TestApplySchemaLegacyMissingFileRow(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer resDB.Close()

	resBookkeepingFresh(resMock)
	rows := sqlmock.NewRows(ledgerRowColumns)
	for _, f := range mustFiles(migrations.ResSQL, "res") {
		rows.AddRow(migrations.Version(f), f, fileChecksum(migrations.ResSQL, "res", f))
	}
	rows.AddRow("9999", "9999-future.sql", nil)
	resMock.ExpectQuery(regexp.QuoteMeta(appliedSQL)).WillReturnRows(rows)

	if err := newResOnlyRunner(resDB).applySchema(context.Background(), "res", resDB, migrations.ResSQL); err != nil {
		t.Fatalf("applySchema with legacy fixture row: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Errorf("res expectations: %v", err)
	}
}

// TestApplySchemaLegacyLedgerUpgrade: a pre-checksum ledger (the CREATE is a
// no-op on the existing table) gets the column via the ALTER success path
// and migrates the missing files cleanly.
func TestApplySchemaLegacyLedgerUpgrade(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer resDB.Close()

	resMock.ExpectExec(`(?i)CREATE TABLE IF NOT EXISTS schema_migrations`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	resMock.ExpectExec(regexp.QuoteMeta(bookkeepingUpgradeDDL)).
		WillReturnResult(sqlmock.NewResult(0, 0)) // legacy table: ALTER succeeds
	resMock.ExpectQuery(regexp.QuoteMeta(appliedSQL)).
		WillReturnRows(sqlmock.NewRows(ledgerRowColumns)) // empty ledger
	applyCycles(resMock, resObjects...)

	if err := newResOnlyRunner(resDB).applySchema(context.Background(), "res", resDB, migrations.ResSQL); err != nil {
		t.Fatalf("applySchema legacy upgrade: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Errorf("res expectations: %v", err)
	}
}
