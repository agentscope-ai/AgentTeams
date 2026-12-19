package task

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func checkpointRow() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"checkpoint_id", "seq", "kind", "name", "state_hash", "state_json", "pinned", "created_at"}).
		AddRow("cp-1", int64(1), "manual", "before-edit", "hash-1", []byte(`{}`), false, metaNow)
}

// TestGetTaskCheckpointEnforcesTaskACL pins the single-checkpoint read gate:
// a member of the task's project can read it, a non-member is hidden before
// the checkpoint row is queried, and a checkpoint id belonging to another
// task/project is not reachable through this task.
func TestGetTaskCheckpointEnforcesTaskACL(t *testing.T) {
	const path = "/internal/v1/tasks/task-1/checkpoints/cp-1"

	t.Run("project member reads the checkpoint", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		mock.ExpectQuery("SELECT .* FROM tasks WHERE id = ?").
			WithArgs("task-1").
			WillReturnRows(taskRow("planned", 1))
		expectACLLoad(mock, "proj-1", "team", [][2]string{{"alice", "reader"}}, nil)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT checkpoint_id, seq, kind, COALESCE(name, ''), state_hash, state_json, pinned, created_at FROM task_checkpoints WHERE task_id = ? AND checkpoint_id = ?")).
			WithArgs("task-1", "cp-1").
			WillReturnRows(checkpointRow())
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Atf-Actor-Type", "human")
		req.Header.Set("X-Atf-Actor", "alice")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"checkpoint_id":"cp-1"`) {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("non-member is hidden before any checkpoint query", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		mock.ExpectQuery("SELECT .* FROM tasks WHERE id = ?").
			WithArgs("task-1").
			WillReturnRows(taskRow("planned", 1))
		expectACLLoad(mock, "proj-1", "team", nil, nil)
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Atf-Actor-Type", "human")
		req.Header.Set("X-Atf-Actor", "outsider")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if w.Header().Get("X-Atf-ACL-Hidden") != "1" {
			t.Fatalf("missing ACL-hidden marker: headers=%v", w.Header())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("checkpoint of another task is not found", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		mock.ExpectQuery("SELECT .* FROM tasks WHERE id = ?").
			WithArgs("task-1").
			WillReturnRows(taskRow("planned", 1))
		expectACLLoad(mock, "proj-1", "team", [][2]string{{"alice", "reader"}}, nil)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT checkpoint_id, seq, kind, COALESCE(name, ''), state_hash, state_json, pinned, created_at FROM task_checkpoints WHERE task_id = ? AND checkpoint_id = ?")).
			WithArgs("task-1", "cp-other").
			WillReturnRows(sqlmock.NewRows([]string{"checkpoint_id", "seq", "kind", "name", "state_hash", "state_json", "pinned", "created_at"}))
		req := httptest.NewRequest(http.MethodGet, "/internal/v1/tasks/task-1/checkpoints/cp-other", nil)
		req.Header.Set("X-Atf-Actor-Type", "human")
		req.Header.Set("X-Atf-Actor", "alice")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("task in another project is hidden", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		mock.ExpectQuery("SELECT .* FROM tasks WHERE id = ?").
			WithArgs("task-b").
			WillReturnRows(taskListMockRows(taskListMockSpec{id: "task-b", projectUID: "proj-2"}))
		expectACLLoad(mock, "proj-2", "team", nil, nil)
		req := httptest.NewRequest(http.MethodGet, "/internal/v1/tasks/task-b/checkpoints/cp-1", nil)
		req.Header.Set("X-Atf-Actor-Type", "human")
		req.Header.Set("X-Atf-Actor", "alice")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if w.Header().Get("X-Atf-ACL-Hidden") != "1" {
			t.Fatalf("missing ACL-hidden marker: headers=%v", w.Header())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}
