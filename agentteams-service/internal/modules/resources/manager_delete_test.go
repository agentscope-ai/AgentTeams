package resources

import (
	"context"
	"regexp"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/outbox"
)

func TestSQLStoreSoftDeleteManager(t *testing.T) {
	store, mock := newMockStore(t)
	uid := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	generation := storeTestNow.UnixNano()
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(
		"SELECT manager_uid FROM managers WHERE name = ? AND deleted_at IS NULL FOR UPDATE",
	)).WithArgs("default").WillReturnRows(sqlmock.NewRows([]string{"manager_uid"}).AddRow(uid))
	mock.ExpectExec(regexp.QuoteMeta(
		"UPDATE managers SET deleted_at = ?, updated_at = ? WHERE name = ? AND deleted_at IS NULL",
	)).WithArgs(storeTestNow, storeTestNow, "default").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO ops.outbox")).WithArgs(
		hexID{},
		outbox.IdemKey("default", generation, "manager_deprovision", uid),
		"default",
		generation,
		"manager_deprovision",
		"controller",
		sqlmock.AnyArg(),
		"pending",
		int64(0),
		storeTestNow,
		storeTestNow,
	).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	if err := store.SoftDeleteManager(context.Background(), "default"); err != nil {
		t.Fatalf("SoftDeleteManager: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestSQLStoreSoftDeleteManagerNotFound(t *testing.T) {
	store, mock := newMockStore(t)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(
		"SELECT manager_uid FROM managers WHERE name = ? AND deleted_at IS NULL FOR UPDATE",
	)).WithArgs("missing").WillReturnRows(sqlmock.NewRows([]string{"manager_uid"}))
	mock.ExpectRollback()
	if err := store.SoftDeleteManager(context.Background(), "missing"); err != ErrNotFound {
		t.Fatalf("SoftDeleteManager err = %v, want ErrNotFound", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}
