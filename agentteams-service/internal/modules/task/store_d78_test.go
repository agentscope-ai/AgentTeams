package task

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestD78WorkflowEventWriter verifies that a status transition writes the
// associated workflow_events row (D78: task_event_id link) inside the same
// transaction, and that the env flag is required.
func TestD78WorkflowEventWriter(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_D78_WORKFLOW_EVENTS", "1")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	const taskID = "task-d78"
	const projectUID = "01D78PROJECT0000000000000"
	const instanceID = "01D78INSTANCE000000000000"
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WithArgs(taskID).
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).
		WillReturnResult(sqlmock.NewResult(55, 1))
	mock.ExpectQuery(regexp.QuoteMeta("FROM workflow_instances WHERE project_uid = ?")).
		WithArgs(projectUID).
		WillReturnRows(sqlmock.NewRows([]string{"instance_id", "team_uid"}).AddRow(instanceID, ""))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM workflow_events WHERE instance_id = ?")).
		WithArgs(instanceID).
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO workflow_events")).
		WillReturnResult(sqlmock.NewResult(8, 1))
	mock.ExpectCommit()

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	task := &Task{ID: taskID, ProjectUID: projectUID}
	if err := insertEvent(context.Background(), tx, task, State("planned"), State("assigned"), "task.status_changed", Action("plan"), Actor{Type: "system", ID: "test"}, "", time.Now()); err != nil {
		t.Fatalf("insertEvent: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// TestD78WorkflowEventWriterDisabled verifies the env gate: with the flag off
// the transition writes only task_events (legacy behaviour).
func TestD78WorkflowEventWriterDisabled(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_D78_WORKFLOW_EVENTS", "0")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WithArgs("task-d78").
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).
		WillReturnResult(sqlmock.NewResult(56, 1))
	mock.ExpectCommit()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	task := &Task{ID: "task-d78", ProjectUID: "01D78PROJECT0000000000000"}
	if err := insertEvent(context.Background(), tx, task, State("planned"), State("assigned"), "task.status_changed", Action("plan"), Actor{Type: "system", ID: "test"}, "", time.Now()); err != nil {
		t.Fatalf("insertEvent: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}
