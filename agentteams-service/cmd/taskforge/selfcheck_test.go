package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

// wantWorkCount is the number of work migrations embedded in this binary;
// the self-check assertions stay in sync with migrations/work without
// hard-coding the number.
func wantWorkCount(t *testing.T) (int, string) {
	t.Helper()
	files, err := migrations.SQLFiles(migrations.WorkSQL, "work")
	if err != nil {
		t.Fatal(err)
	}
	return len(files), migrations.Version(files[len(files)-1])
}

func countRows(n int) *sqlmock.Rows { return sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(n) }

const coreTablesQuery = "SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name IN (?,?,?,?)"

func allCoreRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"table_name"}).
		AddRow("tasks").AddRow("loops").AddRow("workflow_instances").AddRow("attention_records")
}

// An unmigrated work database (no schema_migrations table) fails fast and
// names the expected migration count and latest version.
func TestCheckWorkSchemaUnmigrated(t *testing.T) {
	want, latest := wantWorkCount(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM schema_migrations")).
		WillReturnError(errors.New("Error 1146: Table 'work.schema_migrations' doesn't exist"))

	_, err = checkWorkSchema(context.Background(), db)
	if err == nil {
		t.Fatal("want error for unmigrated work schema, got nil")
	}
	if !strings.Contains(err.Error(), "not migrated") {
		t.Fatalf("error %q must say the schema is not migrated", err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("expected %d", want)) || !strings.Contains(err.Error(), "latest "+latest) {
		t.Fatalf("error %q must name the expected count %d and latest version %s", err, want, latest)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A partially migrated work database fails with the applied/expected pair.
func TestCheckWorkSchemaBehind(t *testing.T) {
	want, latest := wantWorkCount(t)
	if want < 2 {
		t.Skip("degenerate migration set")
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM schema_migrations")).
		WillReturnRows(countRows(want - 1))

	_, err = checkWorkSchema(context.Background(), db)
	if err == nil {
		t.Fatal("want error for behind work schema, got nil")
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("%d of %d", want-1, want)) || !strings.Contains(err.Error(), "latest "+latest) {
		t.Fatalf("error %q must name %d of %d applied and latest %s", err, want-1, want, latest)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A full ledger with a missing core table fails and names the table.
func TestCheckWorkSchemaMissingCoreTable(t *testing.T) {
	want, _ := wantWorkCount(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM schema_migrations")).
		WillReturnRows(countRows(want))
	// everything except attention_records
	mock.ExpectQuery(regexp.QuoteMeta(coreTablesQuery)).
		WillReturnRows(sqlmock.NewRows([]string{"table_name"}).AddRow("tasks").AddRow("loops").AddRow("workflow_instances"))

	_, err = checkWorkSchema(context.Background(), db)
	if err == nil {
		t.Fatal("want error for missing core table, got nil")
	}
	if !strings.Contains(err.Error(), "attention_records") {
		t.Fatalf("error %q must name the missing table", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A fully migrated schema passes and reports the ledger state.
func TestCheckWorkSchemaOK(t *testing.T) {
	want, latest := wantWorkCount(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM schema_migrations")).
		WillReturnRows(countRows(want))
	mock.ExpectQuery(regexp.QuoteMeta(coreTablesQuery)).WillReturnRows(allCoreRows())

	state, err := checkWorkSchema(context.Background(), db)
	if err != nil {
		t.Fatalf("fully migrated schema must pass, got %v", err)
	}
	if state.Applied != want || state.Want != want || state.Latest != latest {
		t.Fatalf("state = %+v, want applied=%d want=%d latest=%s", state, want, want, latest)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A database migrated by a newer line (more rows than this binary embeds)
// passes: the module only requires what it ships.
func TestCheckWorkSchemaNewerDB(t *testing.T) {
	want, _ := wantWorkCount(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM schema_migrations")).
		WillReturnRows(countRows(want + 3))
	mock.ExpectQuery(regexp.QuoteMeta(coreTablesQuery)).WillReturnRows(allCoreRows())

	if _, err := checkWorkSchema(context.Background(), db); err != nil {
		t.Fatalf("newer database must pass, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
