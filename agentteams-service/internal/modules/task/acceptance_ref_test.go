package task

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

const testAcceptanceRef = "mfgraph://ws-1/snap-1"

func TestTransitionAcceptPersistsAcceptanceRef(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_D78_WORKFLOW_EVENTS", "0")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := fixedStore(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).
		WithArgs("task-1").
		WillReturnRows(taskRow("submitted", 3))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*), COALESCE(SUM(CASE WHEN status <> 'completed' THEN 1 ELSE 0 END), 0) FROM tasks WHERE parent_task_id = ?")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"total", "unfinished"}).AddRow(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM task_dependencies WHERE task_id = ? AND state <> 'satisfied'")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET status = ?, version = version + 1, updated_at = ?, submission_id = COALESCE(?, submission_id), blocked_reason = COALESCE(?, blocked_reason), lease_id = NULL, lease_holder_type = NULL, lease_holder_id = NULL, lease_until = NULL WHERE id = ? AND version = ?")).
		WithArgs("completed", plannerNow, nil, nil, "task-1", int64(3)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE task_dependencies SET state = 'satisfied', updated_at = ? WHERE depends_on_task_id = ? AND state = 'pending'")).
		WithArgs(plannerNow, "task-1").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET acceptance_ref = ? WHERE id = ?")).
		WithArgs(testAcceptanceRef, "task-1").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).
		WillReturnResult(sqlmock.NewResult(2, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(3, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).
		WillReturnResult(sqlmock.NewResult(4, 1))
	mock.ExpectExec("UPDATE loops SET status = 'ended'").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("UPDATE loop_occurrences SET status = 'answered'").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("UPDATE loop_occurrences SET status = 'skipped'").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_checkpoints WHERE task_id = ?")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_checkpoints")).
		WillReturnResult(sqlmock.NewResult(5, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT checkpoint_id FROM task_checkpoints WHERE task_id = ? AND kind = 'auto' AND pinned = 0 ORDER BY seq DESC")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"checkpoint_id"}))
	mock.ExpectCommit()

	got, err := s.Transition(context.Background(), "task-1", ActionAccept, Actor{Type: "human", ID: "alice"},
		TransitionOpts{AcceptanceRef: testAcceptanceRef})
	if err != nil {
		t.Fatalf("Transition(accept): %v", err)
	}
	if got.Status != StateCompleted || got.Version != 4 {
		t.Fatalf("task = (%q, %d), want (completed, 4)", got.Status, got.Version)
	}
	if got.AcceptanceRef != testAcceptanceRef {
		t.Fatalf("acceptance_ref = %q, want %q", got.AcceptanceRef, testAcceptanceRef)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestAcceptRejectsOversizedAcceptanceRef(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_D78_WORKFLOW_EVENTS", "0")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := fixedStore(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).
		WithArgs("task-1").
		WillReturnRows(taskRow("submitted", 3))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*), COALESCE(SUM(CASE WHEN status <> 'completed' THEN 1 ELSE 0 END), 0) FROM tasks WHERE parent_task_id = ?")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"total", "unfinished"}).AddRow(0, 0))
	mock.ExpectRollback()

	_, err = s.Transition(context.Background(), "task-1", ActionAccept, Actor{Type: "human", ID: "alice"},
		TransitionOpts{AcceptanceRef: strings.Repeat("x", 1025)})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestGetTaskReturnsAcceptanceRef(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := &Handler{Store: NewStore(db)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).
		WithArgs("t1").
		WillReturnRows(taskListMockRows(taskListMockSpec{
			id: "t1", title: "t", status: "completed", acceptanceRef: testAcceptanceRef,
		}))

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/tasks/t1", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["acceptance_ref"] != testAcceptanceRef {
		t.Fatalf("acceptance_ref = %v, want %q", body["acceptance_ref"], testAcceptanceRef)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestListTasksReturnsAcceptanceRef(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	h := &Handler{Store: NewStore(db)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE 1=1 ORDER BY updated_at DESC, id DESC LIMIT ?")).
		WithArgs(50).
		WillReturnRows(taskListMockRows(taskListMockSpec{
			id: "t1", title: "t", status: "completed", acceptanceRef: testAcceptanceRef,
		}))

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/tasks", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", w.Code, w.Body.String())
	}
	var body struct {
		Tasks []map[string]any `json:"tasks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(body.Tasks) != 1 || body.Tasks[0]["acceptance_ref"] != testAcceptanceRef {
		t.Fatalf("tasks = %v, want one task with acceptance_ref %q", body.Tasks, testAcceptanceRef)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
