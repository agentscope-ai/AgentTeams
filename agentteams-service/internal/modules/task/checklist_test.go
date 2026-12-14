package task

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// P2 checklist A+ unit tests: limits, the CAS gate and the accept gate.
// (HTTP-level coverage lives in test/integration/task_checklist_test.go.)

func checkItems(n int) []ChecklistItem {
	items := make([]ChecklistItem, 0, n)
	for i := 0; i < n; i++ {
		items = append(items, ChecklistItem{Text: "step " + string(rune('a'+i%26)), Done: i%2 == 0})
	}
	return items
}

func TestChecklistLimits(t *testing.T) {
	if _, _, err := normalizeChecklist(checkItems(ChecklistMaxItems + 1)); !errors.Is(err, ErrChecklistTooManyItems) {
		t.Fatalf("51 items: err = %v, want ErrChecklistTooManyItems", err)
	}
	if _, done, err := normalizeChecklist(checkItems(ChecklistMaxItems)); err != nil || done != 25 {
		t.Fatalf("50 items: done=%d err=%v, want done=25 nil", done, err)
	}
	over := strings.Repeat("x", ChecklistMaxItemLen+1)
	if _, _, err := normalizeChecklist([]ChecklistItem{{Text: over}}); !errors.Is(err, ErrChecklistItemTooLong) {
		t.Fatalf("501-char item: err = %v, want ErrChecklistItemTooLong", err)
	}
	// exactly at the cap passes (multibyte runes count as characters)
	at := strings.Repeat("字", ChecklistMaxItemLen)
	if _, _, err := normalizeChecklist([]ChecklistItem{{Text: at}}); err != nil {
		t.Fatalf("500-rune item: err = %v, want nil", err)
	}
	if _, _, err := normalizeChecklist([]ChecklistItem{{Text: "  "}}); !errors.Is(err, ErrChecklistItemEmpty) {
		t.Fatalf("empty item: err = %v, want ErrChecklistItemEmpty", err)
	}
}

func expectChecklistWrite(mock sqlmock.Sqlmock, version int64) {
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).
		WithArgs("task-1").
		WillReturnRows(taskRow("in_progress", version))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET checklist_json")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO ops.audit_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
}

func TestSetChecklistCASSuccess(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := fixedStore(t, db)
	expectChecklistWrite(mock, 3)
	items := []ChecklistItem{{Text: "a", Done: true}, {Text: "b"}, {Text: "c"}}
	got, err := s.SetChecklist(context.Background(), "task-1", items, Actor{Type: "worker", ID: "w1"}, 3)
	if err != nil {
		t.Fatalf("SetChecklist: %v", err)
	}
	if got.ChecklistDone != 1 || got.ChecklistTotal != 3 || got.Version != 4 {
		t.Fatalf("task = done %d total %d version %d, want 1 3 4", got.ChecklistDone, got.ChecklistTotal, got.Version)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestSetChecklistCASConflict(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := fixedStore(t, db)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).
		WithArgs("task-1").
		WillReturnRows(taskRow("in_progress", 4)) // row moved on
	mock.ExpectRollback()
	_, err = s.SetChecklist(context.Background(), "task-1", []ChecklistItem{{Text: "a"}}, Actor{Type: "worker", ID: "w1"}, 3)
	if !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("err = %v, want ErrVersionConflict", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestSetChecklistNotFound(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := fixedStore(t, db)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).
		WithArgs("nope").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	_, err = s.SetChecklist(context.Background(), "nope", []ChecklistItem{{Text: "a"}}, Actor{Type: "worker", ID: "w1"}, 0)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// expectGuard mocks the childStatsTx subquery of guardTaskTransitionTx.
func expectGuard(mock sqlmock.Sqlmock, total, unfinished int) {
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("parent_task_id")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"total", "unfinished"}).AddRow(total, unfinished))
	mock.ExpectRollback()
}

func guardAccept(t *testing.T, total, done, subTotal, subUnfinished int) error {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expectGuard(mock, subTotal, subUnfinished)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	tk := &Task{ID: "task-1", Status: StateSubmitted, ChecklistTotal: total, ChecklistDone: done}
	err = guardTaskTransitionTx(context.Background(), tx, tk, ActionAccept)
	if rerr := tx.Rollback(); err == nil && rerr != nil {
		t.Fatalf("rollback: %v", rerr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
	return err
}

func TestAcceptGateChecklist(t *testing.T) {
	if err := guardAccept(t, 3, 1, 0, 0); !errors.Is(err, ErrChecklistIncomplete) {
		t.Fatalf("1/3 done: err = %v, want ErrChecklistIncomplete", err)
	}
	if err := guardAccept(t, 3, 0, 0, 0); !errors.Is(err, ErrChecklistIncomplete) {
		t.Fatalf("0/3 done: err = %v, want ErrChecklistIncomplete", err)
	}
	if err := guardAccept(t, 3, 3, 0, 0); err != nil {
		t.Fatalf("3/3 done: err = %v, want nil", err)
	}
	if err := guardAccept(t, 0, 0, 0, 0); err != nil {
		t.Fatalf("no checklist: err = %v, want nil", err)
	}
	// unfinished subtasks still win (checked first)
	if err := guardAccept(t, 0, 0, 2, 1); !errors.Is(err, ErrUnfinishedSubtasks) {
		t.Fatalf("subtasks 1/2 unfinished: err = %v, want ErrUnfinishedSubtasks", err)
	}
}

func TestGetChecklist(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := fixedStore(t, db)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT checklist_json, checklist_done, checklist_total, version FROM tasks WHERE id = ?")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"checklist_json", "checklist_done", "checklist_total", "version"}).
			AddRow([]byte(`[{"text":"a","done":true},{"text":"b","done":false}]`), 1, 2, 7))
	cl, version, err := s.GetChecklist(context.Background(), "task-1")
	if err != nil {
		t.Fatalf("GetChecklist: %v", err)
	}
	if version != 7 || cl.Done != 1 || cl.Total != 2 || len(cl.Items) != 2 || !cl.Items[0].Done || cl.Items[1].Done {
		t.Fatalf("cl = %+v version=%d, want items [a done, b open] 1/2 version 7", cl, version)
	}
}

func TestGetChecklistEmpty(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := fixedStore(t, db)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT checklist_json, checklist_done, checklist_total, version FROM tasks WHERE id = ?")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"checklist_json", "checklist_done", "checklist_total", "version"}).
			AddRow(nil, 0, 0, 1))
	cl, _, err := s.GetChecklist(context.Background(), "task-1")
	if err != nil {
		t.Fatalf("GetChecklist: %v", err)
	}
	if cl.Total != 0 || cl.Done != 0 || len(cl.Items) != 0 {
		t.Fatalf("cl = %+v, want empty checklist", cl)
	}
}
