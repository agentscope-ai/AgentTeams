// Forward-only migration runner for the res / ops schemas.
//
// Design:
//   - No external migration tool. Each frozen .sql usually holds one DDL
//     statement (CREATE TABLE IF NOT EXISTS), applied in lexical NNN order.
//     A file may hold several statements: the runner splits them
//     (splitStatements) and executes them sequentially in one transaction,
//     so multi-statement files also work on MySQL 8 (no multiStatements=true).
//   - Cross-instance serialization via the kernel:upgrade row in
//     ops.upgrade_leases (the kernel is the only lease owner): INSERT to
//     acquire, steal-if-expired with an optimistic
//     version check, DELETE only while still the holder.
//   - Per-schema bookkeeping in schema_migrations (runner-internal, not
//     part of the frozen DDL). Each recorded file carries the sha256 of the
//     embedded bytes (checksum_sha256); a boot re-verifies every recorded
//     file against the current embed set and fails closed on drift (frozen
//     migrations are immutable). Pre-existing rows without a checksum are
//     backfilled in place; rows whose file left the embed set fail closed
//     when a checksum was recorded, and warn otherwise.
//   - No bootstrap CREATE DATABASE: the res/ops schemas are pre-created by
//     the installer; the runner works inside the schemas only.
//   - MySQL DDL auto-commits, so the DDL and its bookkeeping INSERT are not
//     one atomic step. That is safe because every R1 statement is
//     idempotent (IF NOT EXISTS): a crash between the two re-applies the
//     statement as a no-op and records it.
//     MySQL has no ADD COLUMN IF NOT EXISTS, so the 0024 ALTER relies on
//     the runner's crash-window safety net instead: a re-applied ALTER
//     failing with ER_DUP_FIELDNAME/ER_DUP_KEYNAME is treated as already
//     applied and its version is recorded. The tolerance applies to every
//     statement in every file, not just 0024: a future migration that
//     collides with an existing object name is recorded as applied with a
//     warning log, so keep column/index names unique per schema.
package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/config"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

// UpgradeLeaseScope is the only upgrade lease the kernel holds.
const UpgradeLeaseScope = "kernel:upgrade"

// UpgradeLeaseHeld reports whether a module activation currently holds the
// global upgrade lease. Background loops (scheduler/scanner/notify publisher)
// consult it to freeze during the upgrade window (55 §5 / A3).
func UpgradeLeaseHeld(ctx context.Context, database *sql.DB) (bool, error) {
	if database == nil {
		return false, nil
	}
	var until time.Time
	err := database.QueryRowContext(ctx, "SELECT lease_until FROM upgrade_leases WHERE scope = ?", UpgradeLeaseScope).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return until.After(time.Now()), nil
}

// leaseTableDDL is byte-identical to ops/0004-upgrade-leases.sql. The first
// instance to start applies it out-of-band because the lease that
// serializes migration runs must exist before any migration can run; the
// versioned 0004 application afterwards is a no-op.
const leaseTableDDL = `CREATE TABLE IF NOT EXISTS upgrade_leases (
  scope VARCHAR(128) NOT NULL PRIMARY KEY,
  holder_id VARCHAR(128) NOT NULL,
  lease_until DATETIME(6) NOT NULL,
  version BIGINT NOT NULL DEFAULT 1,
  updated_at DATETIME(6) NOT NULL
)`

// bookkeepingDDL is the runner-internal version table, created per schema.
const bookkeepingDDL = `CREATE TABLE IF NOT EXISTS schema_migrations (
  version VARCHAR(16) NOT NULL PRIMARY KEY,
  filename VARCHAR(255) NOT NULL,
  checksum_sha256 CHAR(64) NULL,
  applied_at DATETIME(6) NOT NULL
)`

// bookkeepingUpgradeDDL adds the checksum column to ledgers created before
// checksum recording existed. MySQL has no ADD COLUMN IF NOT EXISTS, so a
// fresh table (created with the column by bookkeepingDDL) fails the ALTER
// with ER_DUP_FIELDNAME; that is treated as already upgraded, mirroring
// the 0024 crash-window tolerance.
const bookkeepingUpgradeDDL = `ALTER TABLE schema_migrations ADD COLUMN checksum_sha256 CHAR(64) NULL`

// backfillChecksumSQL fills in the checksum for pre-existing ledger rows
// whose file is still embedded (one statement per row, at boot).
const backfillChecksumSQL = `UPDATE schema_migrations SET checksum_sha256 = ? WHERE version = ? AND checksum_sha256 IS NULL`

// Runner applies the forward-only migrations for the res, ops and work
// schemas. Work is optional: nil means the task module is disabled and the
// work schema is left untouched.
type Runner struct {
	Res    *sql.DB
	Ops    *sql.DB
	Work   *sql.DB
	Cfg    *sql.DB
	Mem    *sql.DB
	Sess   *sql.DB
	Holder string // lease holder identity (service instance)
	Now    func() time.Time
	Log    *slog.Logger
}

// MigrateWithMem runs res, ops and the optional mem schema migrations
// (compatibility wrapper used by the PowerContext mem-schema tests).
func MigrateWithMem(ctx context.Context, resDSN, opsDSN, memDSN string, holder string, lg *slog.Logger) error {
	return MigrateAllWithMem(ctx, resDSN, opsDSN, "", "", memDSN, holder, lg)
}

// Migrate opens its own connections (the long-lived service pools are not
// touched) and runs the migration flow for res and ops. Work is left
// untouched (task module disabled).
func Migrate(ctx context.Context, resDSN, opsDSN string, holder string, lg *slog.Logger) error {
	return MigrateAll(ctx, resDSN, opsDSN, "", "", holder, lg)
}

// MigrateAll runs the migration flow for res, ops and (when set) the task
// module's work schema and the config module's cfg schema.
func MigrateAll(ctx context.Context, resDSN, opsDSN, workDSN, cfgDSN, holder string, lg *slog.Logger) error {
	return MigrateAllWithMem(ctx, resDSN, opsDSN, workDSN, cfgDSN, "", holder, lg)
}

// MigrateAllWithMem also migrates the optional mem schema (PowerContext
// anchor registry) when memDSN is set.
func MigrateAllWithMem(ctx context.Context, resDSN, opsDSN, workDSN, cfgDSN, memDSN, holder string, lg *slog.Logger) error {
	return MigrateAllWithSess(ctx, resDSN, opsDSN, workDSN, cfgDSN, memDSN, "", holder, lg)
}

// MigrateAllWithSess also migrates the optional sess schema (session module)
// when sessDSN is set.
func MigrateAllWithSess(ctx context.Context, resDSN, opsDSN, workDSN, cfgDSN, memDSN, sessDSN, holder string, lg *slog.Logger) error {
	resDB, err := Open(ctx, resDSN)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	defer resDB.Close()
	opsDB, err := Open(ctx, opsDSN)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	defer opsDB.Close()
	var workDB, cfgDB *sql.DB
	if workDSN != "" {
		workDB, err = Open(ctx, workDSN)
		if err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
		defer workDB.Close()
	}
	if cfgDSN != "" {
		cfgDB, err = Open(ctx, cfgDSN)
		if err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
		defer cfgDB.Close()
	}
	var memDB *sql.DB
	if memDSN != "" {
		memDB, err = Open(ctx, memDSN)
		if err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
		defer memDB.Close()
	}
	var sessDB *sql.DB
	if sessDSN != "" {
		sessDB, err = Open(ctx, sessDSN)
		if err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
		defer sessDB.Close()
	}
	return (&Runner{Res: resDB, Ops: opsDB, Work: workDB, Cfg: cfgDB, Mem: memDB, Sess: sessDB, Holder: holder, Now: time.Now, Log: lg}).Migrate(ctx)
}

// Migrate runs the whole flow. It is safe to call on every boot: already
// applied versions are no-ops.
func (r *Runner) Migrate(ctx context.Context) error {
	if r.Log == nil {
		r.Log = slog.Default()
	}
	if r.Now == nil {
		r.Now = time.Now
	}
	if r.Holder == "" {
		r.Holder = "agentteams-service"
	}

	if _, err := r.Ops.ExecContext(ctx, leaseTableDDL); err != nil {
		return fmt.Errorf("migrate: ensure upgrade_leases: %w", err)
	}

	version, err := r.acquireLease(ctx)
	if err != nil {
		return err
	}
	defer r.releaseLease(ctx, version)

	if err := r.applySchema(ctx, "res", r.Res, migrations.ResSQL); err != nil {
		return fmt.Errorf("migrate: res: %w", err)
	}
	if r.Work != nil {
		if err := r.applySchema(ctx, "work", r.Work, migrations.WorkSQL); err != nil {
			return fmt.Errorf("migrate: work: %w", err)
		}
	}
	if err := r.applySchema(ctx, "ops", r.Ops, migrations.OpsSQL); err != nil {
		return fmt.Errorf("migrate: ops: %w", err)
	}
	if r.Cfg != nil {
		if err := r.applySchema(ctx, "cfg", r.Cfg, migrations.CfgSQL); err != nil {
			return fmt.Errorf("migrate: cfg: %w", err)
		}
	}
	if r.Mem != nil {
		if err := r.applySchema(ctx, "mem", r.Mem, migrations.MemSQL); err != nil {
			return fmt.Errorf("migrate: mem: %w", err)
		}
	}
	if r.Sess != nil {
		if err := r.applySchema(ctx, "sess", r.Sess, migrations.SessSQL); err != nil {
			return fmt.Errorf("migrate: sess: %w", err)
		}
	}
	return nil
}

// acquireLease takes the kernel:upgrade lease. A successful INSERT means
// the lease was free; on duplicate key the existing row is checked —
// expired leases are stolen under an optimistic version check, live ones
// yield "another instance upgrading".
func (r *Runner) acquireLease(ctx context.Context) (int64, error) {
	now := r.Now()
	until := now.Add(config.LeaseTTL)

	_, err := r.Ops.ExecContext(ctx,
		"INSERT INTO upgrade_leases (scope, holder_id, lease_until, version, updated_at) VALUES (?, ?, ?, 1, ?)",
		UpgradeLeaseScope, r.Holder, until, now)
	if err == nil {
		return 1, nil
	}
	// *mysql.MySQLError: Error/Is use pointer receivers in
	// go-sql-driver v1.8.1, so the value type does not implement error
	// and errors.As would panic on a value target.
	var me *mysql.MySQLError
	if !errors.As(err, &me) || me.Number != mysqlErrDuplicateEntry {
		return 0, fmt.Errorf("migrate: acquire lease: %w", err)
	}

	var heldUntil time.Time
	var current int64
	if err := r.Ops.QueryRowContext(ctx,
		"SELECT lease_until, version FROM upgrade_leases WHERE scope = ?", UpgradeLeaseScope,
	).Scan(&heldUntil, &current); err != nil {
		return 0, fmt.Errorf("migrate: read lease: %w", err)
	}
	if heldUntil.After(now) {
		return 0, fmt.Errorf("migrate: another instance is upgrading (lease %q held until %s)",
			UpgradeLeaseScope, heldUntil.UTC().Format(time.RFC3339))
	}

	res, err := r.Ops.ExecContext(ctx,
		"UPDATE upgrade_leases SET holder_id = ?, lease_until = ?, version = version + 1, updated_at = ? WHERE scope = ? AND version = ?",
		r.Holder, until, now, UpgradeLeaseScope, current)
	if err != nil {
		return 0, fmt.Errorf("migrate: steal expired lease: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, errors.New("migrate: lost lease race (another instance stole the expired lease)")
	}
	return current + 1, nil
}

// releaseLease drops the lease only while we still hold it (holder +
// version match) — a stolen lease is never deleted.
func (r *Runner) releaseLease(ctx context.Context, version int64) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), PingTimeout)
	defer cancel()
	if _, err := r.Ops.ExecContext(rctx,
		"DELETE FROM upgrade_leases WHERE scope = ? AND holder_id = ? AND version = ?",
		UpgradeLeaseScope, r.Holder, version); err != nil {
		r.Log.Warn("migration lease release failed", "scope", UpgradeLeaseScope, "err", err)
	}
}

// applySchema ensures the bookkeeping table, then applies every embedded
// migration that has not been recorded yet, in NNN order.
func (r *Runner) applySchema(ctx context.Context, name string, pool *sql.DB, fsys embed.FS) error {
	if _, err := pool.ExecContext(ctx, bookkeepingDDL); err != nil {
		return fmt.Errorf("ensure schema_migrations: %w", err)
	}
	if err := r.ensureChecksumColumn(ctx, pool); err != nil {
		return err
	}

	var applied map[string]*ledgerRow
	rows, err := pool.QueryContext(ctx, "SELECT version, filename, checksum_sha256 FROM schema_migrations")
	if err != nil {
		return fmt.Errorf("read schema_migrations: %w", err)
	}
	applied = make(map[string]*ledgerRow)
	for rows.Next() {
		var v string
		var fn string
		var cs sql.NullString
		if err := rows.Scan(&v, &fn, &cs); err != nil {
			rows.Close()
			return err
		}
		row := &ledgerRow{filename: fn}
		if cs.Valid {
			c := cs.String
			row.checksum = &c
		}
		applied[v] = row
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	files, err := migrations.SQLFiles(fsys, name)
	if err != nil {
		return err
	}
	if err := r.verifyLedger(ctx, name, pool, fsys, files, applied); err != nil {
		return err
	}
	for _, f := range files {
		v := migrations.Version(f)
		if applied[v] != nil {
			continue
		}
		if err := r.applyOne(ctx, pool, fsys, name, f, v); err != nil {
			return err
		}
		r.Log.Info("migration applied", "schema", name, "version", v, "file", f)
	}
	return nil
}

// ledgerRow is one schema_migrations row: the recorded file and, when a
// checksum was captured, the recorded sha256 (nil = legacy row, backfilled).
type ledgerRow struct {
	filename string
	checksum *string
}

// ensureChecksumColumn upgrades a pre-checksum ledger in place. A fresh
// table already has the column (bookkeepingDDL), so ER_DUP_FIELDNAME is the
// expected outcome and not an error.
func (r *Runner) ensureChecksumColumn(ctx context.Context, pool *sql.DB) error {
	_, err := pool.ExecContext(ctx, bookkeepingUpgradeDDL)
	if err == nil {
		return nil
	}
	var myerr *mysql.MySQLError
	if errors.As(err, &myerr) && myerr.Number == mysqlErrDupField {
		return nil
	}
	return fmt.Errorf("ensure schema_migrations.checksum_sha256: %w", err)
}

// verifyLedger re-checks every recorded version against the current embed
// set (frozen migrations are immutable): a recorded checksum that no longer
// matches the embedded bytes, a recorded file renamed for the same version,
// or a checksum-carrying row whose file left the embed set, all fail
// closed. Legacy rows without a checksum are backfilled from the embed; a
// checksum-less row whose file left the embed set cannot be verified and
// warns, not errors (manual ledger rows, e.g. integration-test fixtures).
func (r *Runner) verifyLedger(ctx context.Context, name string, pool *sql.DB, fsys embed.FS, files []string, applied map[string]*ledgerRow) error {
	embeddedSet := make(map[string]bool, len(files))
	for _, f := range files {
		embeddedSet[f] = true
	}
	for _, f := range files {
		v := migrations.Version(f)
		row := applied[v]
		if row == nil {
			continue
		}
		if row.filename != f {
			return fmt.Errorf("checksum drift for %s version %s: ledger records %q, embed has %q — frozen migrations are immutable",
				name, v, row.filename, f)
		}
		data, err := migrations.SQL(fsys, name, f)
		if err != nil {
			return err
		}
		sum := fmt.Sprintf("%x", sha256.Sum256(data))
		if row.checksum == nil {
			if _, err := pool.ExecContext(ctx, backfillChecksumSQL, sum, v); err != nil {
				return fmt.Errorf("backfill checksum %s/%s: %w", name, v, err)
			}
			r.Log.Info("ledger checksum backfilled", "schema", name, "version", v, "file", f)
			continue
		}
		if *row.checksum != sum {
			return fmt.Errorf("checksum drift for %s version %s (file %s): recorded %s, embedded %s — frozen migrations are immutable; restore the original file or repair the ledger",
				name, v, f, *row.checksum, sum)
		}
	}
	var missing []string
	for v, row := range applied {
		if !embeddedSet[row.filename] {
			missing = append(missing, v)
		}
	}
	sort.Strings(missing)
	for _, v := range missing {
		row := applied[v]
		if row.checksum != nil {
			return fmt.Errorf("checksum drift for %s version %s: ledger records %q with checksum but the file is no longer embedded — frozen migrations must not be deleted",
				name, v, row.filename)
		}
		r.Log.Warn("ledger row without embedded file; not verified", "schema", name, "version", v, "file", row.filename)
	}
	return nil
}

// applyOne runs a migration file and records its version. A file normally
// holds one statement; multi-statement files are split (splitStatements) and
// executed sequentially inside the same transaction. See the package doc for
// the DDL auto-commit note.
func (r *Runner) applyOne(ctx context.Context, pool *sql.DB, fsys embed.FS, schema, file, version string) error {
	stmt, err := migrations.SQL(fsys, schema, file)
	if err != nil {
		return err
	}
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("apply %s: %w", file, err)
	}
	defer tx.Rollback()
	statements := splitStatements(string(stmt))
	if len(statements) == 0 {
		return fmt.Errorf("apply %s: empty migration", file)
	}
	for _, one := range statements {
		if _, err := tx.ExecContext(ctx, one); err != nil {
			var myerr *mysql.MySQLError
			if errors.As(err, &myerr) && (myerr.Number == mysqlErrDupField || myerr.Number == mysqlErrDupKey) {
				// Crash window documented in the package doc: the DDL
				// auto-committed before the bookkeeping INSERT. The object
				// already exists, so record the version and keep booting.
				r.Log.Warn("migration statement already applied; recording version",
					"file", file, "version", version, "code", myerr.Number)
				continue
			}
			return fmt.Errorf("apply %s: %w", file, err)
		}
	}
	sum := fmt.Sprintf("%x", sha256.Sum256(stmt))
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO schema_migrations (version, filename, checksum_sha256, applied_at) VALUES (?, ?, ?, ?)",
		version, file, sum, r.Now()); err != nil {
		return fmt.Errorf("record %s: %w", file, err)
	}
	return tx.Commit()
}

const (
	mysqlErrDuplicateEntry = 1062 // ER_DUP_ENTRY
	mysqlErrDupField       = 1060 // ER_DUP_FIELDNAME
	mysqlErrDupKey         = 1061 // ER_DUP_KEYNAME
)
