package task

// tests for (the task meta CAS commit), (the service-side complete
// action) and (the INTERRUPTED result status). Store level is
// sqlmock-based (DB-free, the service unit-test convention); handler level
// covers the If-Match status-code contract of PUT /tasks/{id}/meta.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

var metaNow = time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

func metaStore(t *testing.T, db *sql.DB) *Store {
	t.Helper()
	s := NewStore(db)
	s.Now = func() time.Time { return metaNow }
	return s
}

// metaCommitTail mocks the write tail of a CommitTaskMeta that actually
// writes, after the caller has queued the tasks UPDATE expectation itself:
// event seq + insert, audit, outbox, commit.
func metaCommitTail(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
}

func TestCommitTaskMetaHappyPath(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)
	body := map[string]any{
		"id":                 "task-1",
		"project_uid":        "proj-1",
		"status":             "submitted",
		"title":              "new title",
		"priority":           float64(3),
		"execution_identity": map[string]any{"agent_id": "w1"},
		"tasks_plan":         []any{map[string]any{"id": "p1", "title": "step one"}},
	}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("in_progress", 5))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET status = ?, title = ?, description = ?, task_kind = ?, team_id = ?, main_task_id = ?, assignee_type = ?, assignee_id = ?, submission_id = ?, priority = ?, metadata_json = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?")).
		WithArgs("submitted", "new title", "live desc", "main", "team-1", nil, nil, nil, nil, 3, sqlmock.AnyArg(), metaNow, "task-1", int64(5)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	metaCommitTail(t, mock)
	tk, etag, err := s.CommitTaskMeta(context.Background(), "task-1", body, 5, Actor{Type: "user", ID: "u1"})
	if err != nil {
		t.Fatalf("CommitTaskMeta: %v", err)
	}
	if tk.Status != StateSubmitted || tk.Version != 6 || tk.Title != "new title" || tk.Priority != 3 {
		t.Fatalf("task = (%q, %d, %q, %d), want (submitted, 6, new title, 3)", tk.Status, tk.Version, tk.Title, tk.Priority)
	}
	var meta map[string]any
	if err := json.Unmarshal(tk.MetadataJSON, &meta); err != nil {
		t.Fatalf("metadata_json: %v", err)
	}
	if _, ok := meta["execution_identity"]; !ok {
		t.Fatalf("residual lost execution_identity: %v", meta)
	}
	if _, ok := meta["tasks_plan"]; !ok {
		t.Fatalf("residual lost tasks_plan: %v", meta)
	}
	if etag == "" {
		t.Fatal("missing document ETag")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCommitTaskMetaWorkerSubmitAllowed(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)
	body := map[string]any{
		"id": "task-1", "project_uid": "proj-1", "status": "submitted",
		"title": "live title", "description": "live desc", "task_kind": "main",
		"team_id": "team-1", "priority": float64(2),
	}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("in_progress", 5))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET status = ?, title = ?, description = ?, task_kind = ?, team_id = ?, main_task_id = ?, assignee_type = ?, assignee_id = ?, submission_id = ?, priority = ?, metadata_json = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?")).
		WithArgs("submitted", "live title", "live desc", "main", "team-1", nil, nil, nil, nil, 2, nil, metaNow, "task-1", int64(5)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	tk, _, err := s.CommitTaskMeta(context.Background(), "task-1", body, 5, Actor{Type: "worker", ID: "w1"})
	if err != nil {
		t.Fatalf("worker submit commit: %v", err)
	}
	if tk.Status != StateSubmitted {
		t.Fatalf("status = %q, want submitted", tk.Status)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCommitTaskMetaWorkerCannotAssignOrComplete(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any
		from string
	}{
		{
			name: "assignee change",
			body: map[string]any{
				"id": "task-1", "project_uid": "proj-1", "status": "in_progress",
				"assignee_type": "worker", "assignee_id": "w2",
			},
			from: "in_progress",
		},
		{
			name: "self complete",
			body: map[string]any{
				"id": "task-1", "project_uid": "proj-1", "status": "completed",
			},
			from: "submitted",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			s := metaStore(t, db)
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
				WillReturnRows(taskRow(tc.from, 5))
			mock.ExpectRollback()
			_, _, err = s.CommitTaskMeta(context.Background(), "task-1", tc.body, 5, Actor{Type: "worker", ID: "w1"})
			if !errors.Is(err, ErrForbidden) {
				t.Fatalf("err = %v, want ErrForbidden", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestCommitTaskMetaNoOp(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)
	// The document mirrors the current row exactly: no typed change, no
	// residual -> no write, no version bump.
	body := map[string]any{
		"id": "task-1", "status": "in_progress", "title": "live title",
		"description": "live desc", "task_kind": "main", "team_id": "team-1",
		"priority": float64(2),
	}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("in_progress", 5))
	mock.ExpectCommit()
	tk, etag, err := s.CommitTaskMeta(context.Background(), "task-1", body, 5, Actor{Type: "user", ID: "u1"})
	if err != nil {
		t.Fatalf("CommitTaskMeta: %v", err)
	}
	if tk.Version != 5 {
		t.Fatalf("version = %d, want 5 (no-op must not bump)", tk.Version)
	}
	if etag == "" {
		t.Fatal("missing document ETag on no-op")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCommitTaskMetaStaleVersion(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)
	body := map[string]any{"id": "task-1", "status": "submitted"}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("in_progress", 5))
	mock.ExpectRollback()
	_, _, err = s.CommitTaskMeta(context.Background(), "task-1", body, 4, Actor{Type: "user", ID: "u1"})
	if !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("err = %v, want ErrVersionConflict", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCommitTaskMetaIllegalEdge(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)
	// planned -> completed has no edge in the live state machine.
	body := map[string]any{"id": "task-1", "status": "completed"}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("planned", 5))
	mock.ExpectRollback()
	_, _, err = s.CommitTaskMeta(context.Background(), "task-1", body, 5, Actor{Type: "user", ID: "u1"})
	if !errors.Is(err, ErrMetaCommitConflict) {
		t.Fatalf("err = %v, want ErrMetaCommitConflict", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCommitTaskMetaBadStatus(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)
	body := map[string]any{"id": "task-1", "status": "bogus"}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("in_progress", 5))
	mock.ExpectRollback()
	_, _, err = s.CommitTaskMeta(context.Background(), "task-1", body, 5, Actor{Type: "user", ID: "u1"})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCommitTaskMetaMissingStatus(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)
	body := map[string]any{"id": "task-1", "title": "t"}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("in_progress", 5))
	mock.ExpectRollback()
	_, _, err = s.CommitTaskMeta(context.Background(), "task-1", body, 5, Actor{Type: "user", ID: "u1"})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCompleteInProgress(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("in_progress", 5))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM task_artifacts WHERE task_id = ? AND (artifact_id = ? OR name = ?)")).
		WithArgs("task-1", "art-1", "art-1").
		WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET status = ?, version = version + 1, updated_at = ?, submission_id = COALESCE(?, submission_id), blocked_reason = COALESCE(?, blocked_reason), lease_id = NULL, lease_holder_type = NULL, lease_holder_id = NULL, lease_until = NULL WHERE id = ? AND version = ?")).
		WithArgs("completed", metaNow, nil, nil, "task-1", int64(5)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET result_status = ?, result_json = ?, result_digest = ? WHERE id = ?")).
		WithArgs("SUCCESS", []byte("{\"artifacts\":[\"art-1\"],\"report\":\"final report text\"}"), sqlmock.AnyArg(), "task-1").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("UPDATE loops SET status = 'ended'").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("UPDATE loop_occurrences SET status = 'answered'").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("UPDATE loop_occurrences SET status = 'skipped'").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_checkpoints WHERE task_id = ?")).
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_checkpoints")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT checkpoint_id FROM task_checkpoints WHERE task_id = ? AND kind = 'auto'")).
		WillReturnRows(sqlmock.NewRows([]string{"checkpoint_id"}))
	mock.ExpectCommit()
	tk, err := s.Transition(context.Background(), "task-1", ActionComplete, Actor{Type: "user", ID: "u1"},
		TransitionOpts{Report: "final report text", Artifacts: []string{"art-1"}})
	if err != nil {
		t.Fatalf("Transition(complete): %v", err)
	}
	if tk.Status != StateCompleted || tk.Version != 6 || tk.ResultStatus != "SUCCESS" {
		t.Fatalf("task = (%q, %d, %q), want (completed, 6, SUCCESS)", tk.Status, tk.Version, tk.ResultStatus)
	}
	if !strings.Contains(string(tk.ResultJSON), "final report text") {
		t.Fatalf("result_json missing the report: %s", tk.ResultJSON)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCompleteFromPlannedRejected(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("planned", 5))
	mock.ExpectRollback()
	_, err = s.Transition(context.Background(), "task-1", ActionComplete, Actor{Type: "user", ID: "u1"},
		TransitionOpts{Report: "final report text"})
	var terr *TransitionError
	if !errors.As(err, &terr) {
		t.Fatalf("err = %v, want TransitionError", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCompleteWithoutReport(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("in_progress", 5))
	mock.ExpectRollback()
	_, err = s.Transition(context.Background(), "task-1", ActionComplete, Actor{Type: "user", ID: "u1"}, TransitionOpts{})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCompleteUnregisteredArtifact(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("in_progress", 5))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM task_artifacts WHERE task_id = ? AND (artifact_id = ? OR name = ?)")).
		WithArgs("task-1", "ghost", "ghost").
		WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))
	mock.ExpectRollback()
	_, err = s.Transition(context.Background(), "task-1", ActionComplete, Actor{Type: "user", ID: "u1"},
		TransitionOpts{Report: "final report text", Artifacts: []string{"ghost"}})
	if !errors.Is(err, ErrArtifactInvalid) {
		t.Fatalf("err = %v, want ErrArtifactInvalid", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestValidateResultStatusInterrupted(t *testing.T) {
	for _, want := range []string{"SUCCESS", "SUCCESS_WITH_NOTES", "REVISION_NEEDED", "BLOCKED", "INTERRUPTED"} {
		if got, err := ValidateResultStatus(want); err != nil || got != want {
			t.Fatalf("ValidateResultStatus(%q) = (%q, %v), want (%q, nil)", want, got, err, want)
		}
	}
	if _, err := ValidateResultStatus("NOPE"); err == nil {
		t.Fatal("ValidateResultStatus(NOPE) should fail")
	}
}

// TestWriteJSONNoTrailingNewline pins the BUG-① invariant: the task
// module's JSON responses carry no trailing newline, so the MD5 of the raw
// response bytes equals contentETag of the same document bytes on the
// commit side (the ETag/CAS symmetry the workbench conditional-write pair
// depends on).
func TestWriteJSONNoTrailingNewline(t *testing.T) {
	w := httptest.NewRecorder()
	writeJSON(w, http.StatusOK, map[string]any{"id": "task-1", "status": "in_progress"})
	body := w.Body.String()
	if strings.HasSuffix(body, "\n") {
		t.Fatalf("response body has a trailing newline: %q", body)
	}
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("response is not valid JSON: %v", err)
	}
	if m["id"] != "task-1" {
		t.Fatalf("decoded body = %v", m)
	}
}

func TestPutTaskMetaContract(t *testing.T) {
	t.Run("missing If-Match is 428", func(t *testing.T) {
		db, _, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		h := &Handler{Store: NewStore(db)}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		req := httptest.NewRequest(http.MethodPut, "/internal/v1/tasks/task-1/meta", strings.NewReader("{\"id\":\"task-1\",\"status\":\"in_progress\"}"))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusPreconditionRequired {
			t.Fatalf("code = %d, want 428 (body %s)", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "precondition_required") {
			t.Fatalf("body missing precondition_required: %s", w.Body.String())
		}
	})
	t.Run("invalid If-Match is 400", func(t *testing.T) {
		db, _, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		h := &Handler{Store: NewStore(db)}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		req := httptest.NewRequest(http.MethodPut, "/internal/v1/tasks/task-1/meta", strings.NewReader("{\"id\":\"task-1\",\"status\":\"in_progress\"}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", "abc")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("code = %d, want 400 (body %s)", w.Code, w.Body.String())
		}
	})
	t.Run("stale version is 409 conflict_version", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		h := &Handler{Store: NewStore(db)}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
			WillReturnRows(taskRow("in_progress", 5))
		mock.ExpectRollback()
		req := httptest.NewRequest(http.MethodPut, "/internal/v1/tasks/task-1/meta", strings.NewReader("{\"id\":\"task-1\",\"status\":\"submitted\"}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", "4")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusConflict {
			t.Fatalf("code = %d, want 409 (body %s)", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "conflict_version") {
			t.Fatalf("body missing conflict_version: %s", w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
	t.Run("commit returns the taskView with metadata_json and the ETag header", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		s := metaStore(t, db)
		h := &Handler{Store: s}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
			WillReturnRows(taskRow("in_progress", 5))
		mock.ExpectExec("UPDATE tasks SET status = ?").
			WillReturnResult(sqlmock.NewResult(1, 1))
		metaCommitTail(t, mock)
		body := "{\"id\":\"task-1\",\"project_uid\":\"proj-1\",\"status\":\"submitted\",\"execution_identity\":{\"agent_id\":\"w1\"}}"
		req := httptest.NewRequest(http.MethodPut, "/internal/v1/tasks/task-1/meta", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", "5")
		req.Header.Set("X-Atf-Actor-Type", "system")
		req.Header.Set("X-Atf-Actor", "svc-x")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
		}
		if w.Header().Get("ETag") == "" {
			t.Fatal("missing ETag header")
		}
		var view map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if v, _ := view["version"].(float64); v != 6 {
			t.Fatalf("version = %v, want 6", view["version"])
		}
		metaRaw, ok := view["metadata_json"].(map[string]any)
		if !ok {
			t.Fatalf("response missing metadata_json: %v", view)
		}
		ei, _ := metaRaw["execution_identity"].(map[string]any)
		if ei["agent_id"] != "w1" {
			t.Fatalf("residual lost execution_identity: %v", metaRaw)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
	t.Run("view ETag If-Match (current) commits via the row version", func(t *testing.T) {
		// Dual-mode If-Match (a2): the workbench sends back the task
		// view ETag it read from GET /tasks/{id}/meta (MD5 of the response
		// bytes). The handler resolves the current row's view digest,
		// accepts a match, and commits against the true row version (the
		// row-lock CAS stays the authoritative guard).
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		h := &Handler{Store: metaStore(t, db)}
		// Pre-read through the store's own scan path so the test holds the
		// exact view digest the handler will compare against.
		mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
			WillReturnRows(taskRow("in_progress", 5))
		cur, gerr := h.Store.Get(context.Background(), "task-1")
		if gerr != nil {
			t.Fatalf("pre-read: %v", gerr)
		}
		docETag, verr := taskViewETag(cur)
		if verr != nil {
			t.Fatalf("taskViewETag: %v", verr)
		}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
			WillReturnRows(taskRow("in_progress", 5)) // document-CAS read (Store.Get, no tx)
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
			WillReturnRows(taskRow("in_progress", 5)) // row lock inside CommitTaskMeta
		mock.ExpectExec("UPDATE tasks SET status = ?").
			WillReturnResult(sqlmock.NewResult(1, 1))
		metaCommitTail(t, mock)
		body := "{\"id\":\"task-1\",\"project_uid\":\"proj-1\",\"status\":\"submitted\"}"
		req := httptest.NewRequest(http.MethodPut, "/internal/v1/tasks/task-1/meta", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", docETag)
		req.Header.Set("X-Atf-Actor-Type", "system")
		req.Header.Set("X-Atf-Actor", "svc-x")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
		}
		if w.Header().Get("ETag") == "" {
			t.Fatal("missing ETag header")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
	t.Run("view ETag If-Match (stale) is 409 conflict", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		h := &Handler{Store: metaStore(t, db)}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
			WillReturnRows(taskRow("in_progress", 5))
		body := "{\"id\":\"task-1\",\"project_uid\":\"proj-1\",\"status\":\"submitted\"}"
		req := httptest.NewRequest(http.MethodPut, "/internal/v1/tasks/task-1/meta", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", strings.Repeat("ab", 16)) // well-formed digest shape, never the current one
		req.Header.Set("X-Atf-Actor-Type", "system")
		req.Header.Set("X-Atf-Actor", "svc-x")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusConflict {
			t.Fatalf("code = %d, want 409 (body %s)", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "\"code\":\"conflict\"") {
			t.Fatalf("body missing conflict code: %s", w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}

// TestCreateTaskPersistsMetadataJSON pins the lossless-migration
// invariant on the create path: the metadata_json residual supplied at
// create time must reach tasks.metadata_json (r1Backend.CreateTaskMeta
// sends the whole protocol document verbatim; a dropped residual would
// make the first read-back lossy — create -> read -> commit would
// silently truncate the protocol document to its typed fields).
func TestCreateTaskPersistsMetadataJSON(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)

	doc := []byte(`{"tasks_plan":[{"id":"p1","title":"step one"}],"execution_identity":{"agent_id":"w1"}}`)
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO tasks")).
		WithArgs(
			"task-9", nil, nil, nil, // id / project_uid / parent_task_id / executing_team_id
			"main", nil, nil, "team", nil, // task_kind / team_id / main_task_id / scope_type / scope_id
			"title nine", nil, "planned", 0, // title / description / status / priority
			nil, nil, "user", "u1", "r4", // assignee_type / assignee_id / creator_type / creator_id / decision_class
			metaNow, metaNow, // created_at / updated_at
			nil, nil, nil, nil, nil, // retry_of / source_event / final_recipient_type / final_recipient_id / dispatch_agent
			nil,         // origin_room_id (D1 rooms: unset here)
			string(doc), // metadata_json (the pin)
		).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	// Creator fields are handler-layer wiring (createTask copies the actor);
	// at store level they ride on the Task literal.
	created, err := s.Create(context.Background(), &Task{ID: "task-9", Title: "title nine", CreatorType: "user", CreatorID: "u1", MetadataJSON: doc}, Actor{Type: "user", ID: "u1"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(created.MetadataJSON) == 0 {
		t.Fatal("returned row lost the metadata_json residual")
	}
	var back map[string]any
	if err := json.Unmarshal(created.MetadataJSON, &back); err != nil {
		t.Fatalf("residual decode: %v", err)
	}
	if _, ok := back["tasks_plan"]; !ok {
		t.Fatal("tasks_plan missing from residual")
	}

}

// TestCreateTaskNoResidualStoresNull pins the NULL branch of the same
// INSERT (metadata_json omitted on the wire -> column stays NULL).
func TestCreateTaskNoResidualStoresNull(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO tasks")).
		WithArgs(
			"task-10", nil, nil, nil, "main", nil, nil, "team", nil, "plain",
			nil, "planned", 0, nil, nil, "user", "u1", "r4", metaNow, metaNow,
			nil, nil, nil, nil, nil, nil, nil, // lineage x5 + origin_room_id + metadata_json stay NULL
		).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	if _, err := s.Create(context.Background(), &Task{ID: "task-10", Title: "plain", CreatorType: "user", CreatorID: "u1"}, Actor{Type: "user", ID: "u1"}); err != nil {
		t.Fatalf("Create (no residual): %v", err)
	}
}

// TestPutTaskMetaRejectsMetadataJSONKey pins the shape guard for the
// metadata_json double-wrap incident (11-27 probe): the service's
// storage column name is never a key of the protocol meta.json document;
// a body carrying it (a serialized service view sent back) is a 400,
// not a write. The guard fires before any DB interaction.
func TestPutTaskMetaRejectsMetadataJSONKey(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	h := &Handler{Store: NewStore(db)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/tasks/task-1/meta", strings.NewReader(
		"{\"id\":\"task-1\",\"status\":\"submitted\",\"metadata_json\":{\"execution_identity\":{\"agent_id\":\"w1\"}}}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-Match", "5")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400 (body %s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "invalid_request") {
		t.Fatalf("body missing invalid_request: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "metadata_json") {
		t.Fatalf("body missing the metadata_json explanation: %s", w.Body.String())
	}
}

// TestPutTaskMetaResponseCarriesETagField pins (d.1): the 200 response
// body materializes the new ETag as a field (shape symmetry with the
// project meta commit's {"document":..., "etag":...}) because the
// TeamHarness client reads it from the body, not the header alone.
func TestPutTaskMetaResponseCarriesETagField(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)
	h := &Handler{Store: s}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("in_progress", 5))
	mock.ExpectExec("UPDATE tasks SET status = ?").
		WillReturnResult(sqlmock.NewResult(1, 1))
	metaCommitTail(t, mock)
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/tasks/task-1/meta", strings.NewReader(
		"{\"id\":\"task-1\",\"status\":\"submitted\"}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-Match", "5")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	var view map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	bodyETag, _ := view["etag"].(string)
	headerETag := w.Header().Get("ETag")
	if bodyETag == "" {
		t.Fatalf("response body missing the etag field: %v", view)
	}
	if bodyETag != headerETag {
		t.Fatalf("body etag %q != header ETag %q", bodyETag, headerETag)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestCommitTaskMetaMicrosecondPrecision pins (d.2): the commit's
// updated_at is truncated to microsecond precision = the storage domain
// of DATETIME(6), so the write-response serialization and the
// read-response serialization stay in the same byte domain (the ETag
// comparison only compares like-for-like bytes).
func TestCommitTaskMetaMicrosecondPrecision(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := NewStore(db)
	// A nanosecond-precision clock: the pre-fix code would have
	// persisted 123456789 ns; the fix persists 123456 us.
	nanoNow := time.Date(2026, 11, 21, 12, 0, 0, 123456789, time.UTC)
	s.Now = func() time.Time { return nanoNow }
	body := map[string]any{"id": "task-1", "status": "submitted"}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("in_progress", 5))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET status = ?, title = ?, description = ?, task_kind = ?, team_id = ?, main_task_id = ?, assignee_type = ?, assignee_id = ?, submission_id = ?, priority = ?, metadata_json = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?")).
		WithArgs("submitted", sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), nil, nil, nil, nil, sqlmock.AnyArg(), sqlmock.AnyArg(), nanoNow.Truncate(time.Microsecond), "task-1", int64(5)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	metaCommitTail(t, mock)
	_, _, err = s.CommitTaskMeta(context.Background(), "task-1", body, 5, Actor{Type: "user", ID: "u1"})
	if err != nil {
		t.Fatalf("CommitTaskMeta: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
