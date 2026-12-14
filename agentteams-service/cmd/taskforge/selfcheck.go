// Work-schema self-check for the supervised task module (U5-2).
//
// The kernel runs the canonical work migrations at boot before it starts the
// supervised module, but the module binary can also be started standalone
// (dev, acceptance, manual bring-up). In that case nothing else validates
// the work schema, so the module fails fast at startup instead of serving
// a half-migrated database. The check is read-only: migrating the schema
// stays the kernel's job.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

// workCoreTables are the tables the task module reads and writes on its
// routes. Their existence is a stronger signal than the ledger count alone:
// a tampered or partial ledger that lacks the real DDL must fail too.
// The numbers are the canonical work migrations that create them
// (agentteams-service/migrations/work).
var workCoreTables = []struct {
	name  string
	since string
}{
	{"tasks", "0003"},
	{"loops", "0009"},
	{"workflow_instances", "0014"},
	{"attention_records", "0036"},
}

// SchemaState is the outcome of the work-schema self-check.
type SchemaState struct {
	Applied int    // rows in work.schema_migrations
	Want    int    // migrations embedded in this binary
	Latest  string // version (NNN) of the newest embedded migration
}

// checkWorkSchema validates the work database against the embedded work
// migration set before the module serves traffic:
//
//  1. schema_migrations must exist and hold at least as many rows as the
//     embedded work migrations (the kernel runner records one row per
//     applied file; a shorter ledger means the database is behind this
//     binary);
//  2. the core tables must exist in the DSN's schema.
//
// A database migrated by a newer line (more rows than embedded) passes:
// the module only requires what it ships.
func checkWorkSchema(ctx context.Context, work *sql.DB) (*SchemaState, error) {
	files, err := migrations.SQLFiles(migrations.WorkSQL, "work")
	if err != nil {
		return nil, err
	}
	state := &SchemaState{Want: len(files), Latest: migrations.Version(files[len(files)-1])}

	err = work.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&state.Applied)
	if err != nil {
		return nil, fmt.Errorf("work schema is not migrated: %w; expected %d applied work migrations (latest %s) — the kernel (agentteams-service boot) runs migrations before the task module starts",
			err, state.Want, state.Latest)
	}
	if state.Applied < state.Want {
		return nil, fmt.Errorf("work schema is behind: %d of %d work migrations applied (expected latest %s) — run the kernel migrations before starting the task module",
			state.Applied, state.Want, state.Latest)
	}

	placeholders := strings.TrimRight(strings.Repeat("?,", len(workCoreTables)), ",")
	q := "SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name IN (" + placeholders + ")"
	args := make([]any, len(workCoreTables))
	for i, t := range workCoreTables {
		args[i] = t.name
	}
	rows, err := work.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("query core work tables: %w", err)
	}
	defer rows.Close()
	present := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var missing []string
	for _, t := range workCoreTables {
		if !present[t.name] {
			missing = append(missing, t.name+" (since "+t.since+")")
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("work schema is missing core tables %s although %d work migrations are recorded (expected %d, latest %s) — the ledger and the DDL disagree; re-run the kernel migrations or restore the work schema",
			strings.Join(missing, ", "), state.Applied, state.Want, state.Latest)
	}
	return state, nil
}
