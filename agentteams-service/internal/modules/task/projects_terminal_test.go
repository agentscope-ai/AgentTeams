// R249 #14㉜ contract-consistency tests: the project lifecycle terminal
// fence (pause/resume/complete/cancel refused on a settled project), the
// complete precondition (every task must be terminal, server-enforced like
// the CLI contract), and the task-start coupling (no start inside a
// settled project).
package task

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

func TestProjectActionRefusedOnTerminalProject(t *testing.T) {
	owner := Actor{Type: "user", ID: "owner-1"}
	for _, action := range []string{"pause", "resume", "complete", "cancel"} {
		t.Run(action+" on completed", func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock.New: %v", err)
			}
			t.Cleanup(func() { db.Close() })
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
				WillReturnRows(lifecycleProjectRow("completed", "", 7))
			mock.ExpectRollback()
			s := &Store{DB: db}
			_, err = s.ProjectAction(context.Background(), "prj1", action, "user", 0, owner)
			if !errors.Is(err, ErrProjectTerminal) {
				t.Fatalf("err = %v, want ErrProjectTerminal", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("expectations: %v", err)
			}
		})
	}
	// The observed resurrection defect: resume on a completed project used
	// to answer 200 and flip completed -> active.
	t.Run("resume on cancelled stays refused", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
			WillReturnRows(lifecycleProjectRow("cancelled", "", 9))
		mock.ExpectRollback()
		s := &Store{DB: db}
		if _, err := s.ProjectAction(context.Background(), "prj1", "resume", "user", 0, owner); !errors.Is(err, ErrProjectTerminal) {
			t.Fatalf("err = %v, want ErrProjectTerminal", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}

func TestProjectCompleteRefusesNonTerminalTasks(t *testing.T) {
	owner := Actor{Type: "user", ID: "owner-1"}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
		WillReturnRows(lifecycleProjectRow("active", "", 5))
	mock.ExpectQuery("FROM tasks WHERE project_uid").
		WillReturnRows(sqlmock.NewRows([]string{"id", "status"}).
			AddRow("t1", "planned").AddRow("t2", "in_progress"))
	mock.ExpectRollback()
	s := &Store{DB: db}
	_, err = s.ProjectAction(context.Background(), "prj1", "complete", "user", 0, owner)
	if !errors.Is(err, ErrProjectTasksNotTerminal) {
		t.Fatalf("err = %v, want ErrProjectTasksNotTerminal", err)
	}
	if !strings.Contains(err.Error(), "t1(planned)") || !strings.Contains(err.Error(), "t2(in_progress)") {
		t.Fatalf("non-terminal task list missing from error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestProjectCompleteSucceedsWhenAllTasksTerminal(t *testing.T) {
	owner := Actor{Type: "user", ID: "owner-1"}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
		WillReturnRows(lifecycleProjectRow("active", "", 5))
	mock.ExpectQuery("FROM tasks WHERE project_uid").
		WillReturnRows(sqlmock.NewRows([]string{"id", "status"}))
	mock.ExpectExec("UPDATE projects SET status").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery("SELECT instance_id FROM workflow_instances WHERE project_uid").
		WillReturnRows(sqlmock.NewRows([]string{"instance_id"}).AddRow("pi1"))
	mock.ExpectExec("UPDATE workflow_instances SET status = 'completed'").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery("SELECT COALESCE\\(MAX\\(seq\\), 0\\) \\+ 1 FROM workflow_events").
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(3))
	mock.ExpectExec("INSERT INTO workflow_events").
		WithArgs(sqlmock.AnyArg(), "prj1", "pi1", 3, "project_completed", "user", "owner-1", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(3, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(4, 1))
	mock.ExpectExec("INSERT INTO task_outbox").
		WillReturnResult(sqlmock.NewResult(5, 1))
	mock.ExpectCommit()
	s := &Store{DB: db}
	p, err := s.ProjectAction(context.Background(), "prj1", "complete", "user", 0, owner)
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if p.Status != "completed" || p.Version != 6 {
		t.Fatalf("project = (%q, %d), want (completed, 6)", p.Status, p.Version)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestTaskStartRefusedInsideTerminalProject(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	mock.ExpectBegin()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("FROM tasks WHERE parent_task_id").
		WillReturnRows(sqlmock.NewRows([]string{"total", "unfinished"}).AddRow(0, 0))
	mock.ExpectQuery("SELECT status FROM projects WHERE project_uid").
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("completed"))
	t2 := &Task{ID: "t1", ProjectUID: "prj1", Status: StateAssigned}
	err = guardTaskTransitionTx(context.Background(), tx, t2, ActionStart)
	if !errors.Is(err, ErrProjectTerminal) {
		t.Fatalf("err = %v, want ErrProjectTerminal", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestTaskStartAllowedInsideActiveProject(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	mock.ExpectBegin()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("FROM tasks WHERE parent_task_id").
		WillReturnRows(sqlmock.NewRows([]string{"total", "unfinished"}).AddRow(0, 0))
	mock.ExpectQuery("SELECT status FROM projects WHERE project_uid").
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("active"))
	t2 := &Task{ID: "t1", ProjectUID: "prj1", Status: StateAssigned}
	if err := guardTaskTransitionTx(context.Background(), tx, t2, ActionStart); err != nil {
		t.Fatalf("start in an active project must proceed: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestProjectTerminalGuardTx(t *testing.T) {
	ctx := context.Background()
	// A missing projectUID or an unknown project row keeps the task-level
	// state machine in charge.
	if err := projectTerminalGuardTx(ctx, nil, ""); err != nil {
		t.Fatalf("empty project uid: %v", err)
	}
	for status, want := range map[string]bool{"completed": true, "cancelled": true, "active": false, "paused": false} {
		t.Run(status, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock.New: %v", err)
			}
			t.Cleanup(func() { db.Close() })
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT status FROM projects WHERE project_uid").
				WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow(status))
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			got := projectTerminalGuardTx(ctx, tx, "prj1")
			if (got != nil) != want {
				t.Fatalf("status %q: err = %v, want terminal=%v", status, got, want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("expectations: %v", err)
			}
		})
	}
	t.Run("unknown project row", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT status FROM projects WHERE project_uid").
			WillReturnError(sql.ErrNoRows)
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := projectTerminalGuardTx(ctx, tx, "prj-gone"); err != nil {
			t.Fatalf("unknown project row must not block start: %v", err)
		}
	})
}
