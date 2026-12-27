package meta

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
)

func TestCreateExportJob(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_export_jobs")).
		WithArgs("team", "t1", "json", ExportJobStatusPending, now, now).
		WillReturnResult(sqlmock.NewResult(9, 1))
	id, err := store.CreateExportJob(context.Background(),
		memory.Anchor{Kind: memory.KindTeam, ID: "t1"}, "json", now)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if id != 9 {
		t.Fatalf("id = %d, want 9", id)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestCreateExportJobRejectsBadInput(t *testing.T) {
	store, _ := testStore(t)
	if _, err := store.CreateExportJob(context.Background(),
		memory.Anchor{Kind: memory.KindTeam, ID: ""}, "json", fixedTime()); !errors.Is(err, memory.ErrInvalidAnchor) {
		t.Fatalf("err = %v, want ErrInvalidAnchor", err)
	}
	if _, err := store.CreateExportJob(context.Background(),
		memory.Anchor{Kind: memory.KindTeam, ID: "t1"}, "", fixedTime()); err == nil {
		t.Fatal("empty format must be rejected")
	}
}

const exportJobRowCols = "id, anchor_type, anchor_id, format, status, object_key, sha256, error, created_at, updated_at"

func TestGetExportJobDoneRow(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	rows := sqlmock.NewRows([]string{"id", "anchor_type", "anchor_id", "format", "status",
		"object_key", "sha256", "error", "created_at", "updated_at"}).
		AddRow(int64(3), "team", "t1", "json", ExportJobStatusDone,
			"memory-exports/team/t1/k", "abc123", nil, now, now)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + exportJobRowCols + " FROM memory_export_jobs WHERE id = ?")).
		WithArgs(int64(3)).
		WillReturnRows(rows)
	j, err := store.GetExportJob(context.Background(), 3)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if j.ID != 3 || j.Status != ExportJobStatusDone || j.ObjectKey != "memory-exports/team/t1/k" || j.SHA256 != "abc123" {
		t.Fatalf("job = %+v", j)
	}
	if j.Anchor.Kind != memory.KindTeam || j.Anchor.ID != "t1" {
		t.Fatalf("anchor = %+v", j.Anchor)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestGetExportJobNotFound(t *testing.T) {
	store, mock := testStore(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + exportJobRowCols + " FROM memory_export_jobs WHERE id = ?")).
		WithArgs(int64(99)).
		WillReturnError(sql.ErrNoRows)
	_, err := store.GetExportJob(context.Background(), 99)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("err = %v, want sql.ErrNoRows", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPendingExportJobsOrdered(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	rows := sqlmock.NewRows([]string{"id", "anchor_type", "anchor_id", "format", "status",
		"object_key", "sha256", "error", "created_at", "updated_at"}).
		AddRow(int64(1), "human", "h1", "markdown", ExportJobStatusPending, nil, nil, nil, now, now).
		AddRow(int64(2), "human", "h1", "json", ExportJobStatusPending, nil, nil, nil, now, now)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT "+exportJobRowCols+" FROM memory_export_jobs WHERE status = ? ORDER BY id LIMIT ?")).
		WithArgs(ExportJobStatusPending, 2).
		WillReturnRows(rows)
	jobs, err := store.PendingExportJobs(context.Background(), 2)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(jobs) != 2 || jobs[0].ID != 1 || jobs[1].ID != 2 {
		t.Fatalf("jobs = %+v", jobs)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestClaimExportJobWinAndLose(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectExec(regexp.QuoteMeta("UPDATE memory_export_jobs SET status = ?, updated_at = ? WHERE id = ? AND status = ?")).
		WithArgs(ExportJobStatusRunning, now, int64(1), ExportJobStatusPending).
		WillReturnResult(sqlmock.NewResult(0, 1))
	claimed, err := store.ClaimExportJob(context.Background(), 1, now)
	if err != nil || !claimed {
		t.Fatalf("claim win: claimed=%v err=%v", claimed, err)
	}
	mock.ExpectExec(regexp.QuoteMeta("UPDATE memory_export_jobs SET status = ?, updated_at = ? WHERE id = ? AND status = ?")).
		WithArgs(ExportJobStatusRunning, now, int64(2), ExportJobStatusPending).
		WillReturnResult(sqlmock.NewResult(0, 0))
	claimed, err = store.ClaimExportJob(context.Background(), 2, now)
	if err != nil || claimed {
		t.Fatalf("claim lose: claimed=%v err=%v (want false, nil)", claimed, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRecordExport(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_exports")).
		WithArgs("team", "t1", "json", "memory-exports/team/t1/k", "abc123", now).
		WillReturnResult(sqlmock.NewResult(5, 1))
	id, err := store.RecordExport(context.Background(), Export{
		Anchor: memory.Anchor{Kind: memory.KindTeam, ID: "t1"},
		Format: "json", ObjectKey: "memory-exports/team/t1/k",
		SHA256: "abc123", CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if id != 5 {
		t.Fatalf("id = %d, want 5", id)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestTxHandleCompleteExportJob verifies the atomic success fact: job row
// running -> done, memory_exports row, storage_refs upsert and the
// memory.export.done outbox event all in one transaction.
func TestTxHandleCompleteExportJob(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	a := memory.Anchor{Kind: memory.KindTeam, ID: "t1"}
	objectKey := "memory-exports/team/t1/x"
	sha := "abc123"

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("UPDATE memory_export_jobs\n  SET status = ?, object_key = ?, sha256 = ?, updated_at = ?")).
		WithArgs(ExportJobStatusDone, objectKey, sha, now, int64(3), ExportJobStatusRunning).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_exports")).
		WithArgs("team", "t1", "json", objectKey, sha, now).
		WillReturnResult(sqlmock.NewResult(12, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO storage_refs")).
		WithArgs(objectKey, sha, int64(2048), "export", "3", now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_outbox")).
		// Plain string: sqlmock compares WithArgs values by exact
		// reflect.DeepEqual (no regex on the argument path).
		WithArgs("export", "3", "team", "t1", "memory.export.done", `{"event_type":"memory.export.done","job_id":3,"anchor":"team:t1","format":"json","object_key":"memory-exports/team/t1/x","sha256":"abc123","size_bytes":2048,"timestamp":"2023-11-14T22:13:20Z"}`, now).
		WillReturnResult(sqlmock.NewResult(41, 1))
	mock.ExpectCommit()

	err := store.Tx(context.Background(), func(h TxHandle) error {
		return h.CompleteExportJob(context.Background(), 3, objectKey, sha, 2048, a, "json", now)
	})
	if err != nil {
		t.Fatalf("tx: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestTxHandleCompleteExportJobStateRace verifies the running -> done update
// affecting zero rows aborts the whole transaction with ErrExportJobState
// (nothing commits: no exports row, no ref, no event).
func TestTxHandleCompleteExportJobStateRace(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("UPDATE memory_export_jobs\n  SET status = ?, object_key = ?, sha256 = ?, updated_at = ?")).
		WithArgs(ExportJobStatusDone, "k", "s", now, int64(3), ExportJobStatusRunning).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()
	err := store.Tx(context.Background(), func(h TxHandle) error {
		return h.CompleteExportJob(context.Background(), 3, "k", "s", 10,
			memory.Anchor{Kind: memory.KindTeam, ID: "t1"}, "json", now)
	})
	if !errors.Is(err, ErrExportJobState) {
		t.Fatalf("err = %v, want ErrExportJobState", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestTxHandleFailExportJob verifies the failure fact: job row -> failed +
// the memory.export.failed event in one transaction.
func TestTxHandleFailExportJob(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("UPDATE memory_export_jobs\n  SET status = ?, error = ?, updated_at = ?")).
		WithArgs(ExportJobStatusFailed, "backend export failed: boom", now, int64(7), ExportJobStatusPending, ExportJobStatusRunning).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_outbox")).
		WithArgs("export", "7", "human", "h1", "memory.export.failed", `{"event_type":"memory.export.failed","job_id":7,"anchor":"human:h1","error":"backend export failed: boom","timestamp":"2023-11-14T22:13:20Z"}`, now).
		WillReturnResult(sqlmock.NewResult(42, 1))
	mock.ExpectCommit()
	err := store.Tx(context.Background(), func(h TxHandle) error {
		return h.FailExportJob(context.Background(), 7, "backend export failed: boom",
			memory.Anchor{Kind: memory.KindHuman, ID: "h1"}, now)
	})
	if err != nil {
		t.Fatalf("tx: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestTxHandleFailExportJobAlreadyTerminal verifies a job that already left
// pending/running records nothing (no event row, clean commit).
func TestTxHandleFailExportJobAlreadyTerminal(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("UPDATE memory_export_jobs\n  SET status = ?, error = ?, updated_at = ?")).
		WithArgs(ExportJobStatusFailed, "too late", now, int64(7), ExportJobStatusPending, ExportJobStatusRunning).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	err := store.Tx(context.Background(), func(h TxHandle) error {
		return h.FailExportJob(context.Background(), 7, "too late",
			memory.Anchor{Kind: memory.KindHuman, ID: "h1"}, now)
	})
	if err != nil {
		t.Fatalf("tx: %v (want nil for already-terminal job)", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestLatestDoneExportJobDoneRow verifies the ops-face accessor: newest
// status=done job per anchor, id descending (design 1412-02 §4.3 last
// export).
func TestLatestDoneExportJobDoneRow(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	rows := sqlmock.NewRows([]string{"id", "anchor_type", "anchor_id", "format", "status",
		"object_key", "sha256", "error", "created_at", "updated_at"}).
		AddRow(int64(7), "human", "alice", "markdown", ExportJobStatusDone,
			"memory-exports/human/alice/k", "f317f3e5", nil, now.Add(-time.Hour), now)
	query := `SELECT ` + exportJobColumns + ` FROM memory_export_jobs
		 WHERE anchor_type = ? AND anchor_id = ? AND status = ?
		 ORDER BY id DESC LIMIT 1`
	mock.ExpectQuery(regexp.QuoteMeta(query)).
		WithArgs("human", "alice", ExportJobStatusDone).
		WillReturnRows(rows)
	j, err := store.LatestDoneExportJob(context.Background(),
		memory.Anchor{Kind: memory.KindHuman, ID: "alice"})
	if err != nil {
		t.Fatalf("latest: %v", err)
	}
	if j.ID != 7 || j.Status != ExportJobStatusDone || j.Format != "markdown" ||
		j.ObjectKey != "memory-exports/human/alice/k" || j.Anchor.ID != "alice" {
		t.Fatalf("job = %+v", j)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestLatestDoneExportJobNoRows(t *testing.T) {
	store, mock := testStore(t)
	query := `SELECT ` + exportJobColumns + ` FROM memory_export_jobs
		 WHERE anchor_type = ? AND anchor_id = ? AND status = ?
		 ORDER BY id DESC LIMIT 1`
	mock.ExpectQuery(regexp.QuoteMeta(query)).
		WithArgs("team", "t1", ExportJobStatusDone).
		WillReturnError(sql.ErrNoRows)
	if _, err := store.LatestDoneExportJob(context.Background(),
		memory.Anchor{Kind: memory.KindTeam, ID: "t1"}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("err = %v, want sql.ErrNoRows", err)
	}
}

func TestLatestDoneExportJobRejectsBadInput(t *testing.T) {
	store, _ := testStore(t)
	if _, err := store.LatestDoneExportJob(context.Background(),
		memory.Anchor{Kind: memory.KindTeam, ID: ""}); !errors.Is(err, memory.ErrInvalidAnchor) {
		t.Fatalf("err = %v, want ErrInvalidAnchor", err)
	}
}
