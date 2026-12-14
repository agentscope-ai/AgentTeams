package task

import (
	"net/http"
	"net/http/httptest"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// TestRequestGuardDeny403 pins the P1-B service deny guard: one 403 from a
// task handler leaves exactly one ops.audit_events deny row (action
// authz.deny) with the caller and path-subject attribution, and the client
// still receives the original 403.
func TestRequestGuardDeny403(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db)}
	pattern := "POST /internal/v1/tasks/{id}/start"
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO .*audit_events").
		WithArgs("", nil, "", "w2", nil, nil, nil, nil, "task-1", "authz.deny", nil, "deny", "403 on "+pattern, nil, nil, "service", nil, nil, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	hdl := h.requestGuard(pattern, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks/task-1/start", nil)
	req.SetPathValue("id", "task-1")
	req.Header.Set("X-Atf-Actor", "w2")
	w := httptest.NewRecorder()
	hdl(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// TestRequestGuardNoDenyOn2xx pins that allowed requests write no deny row
// and no audit row at all (allow rows are the handler's own same-tx job).
func TestRequestGuardNoDenyOn2xx(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db)}
	hdl := h.requestGuard("GET /internal/v1/tasks/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/tasks/task-1", nil)
	req.SetPathValue("id", "task-1")
	w := httptest.NewRecorder()
	hdl(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected DB calls: %v", err)
	}
}

// TestRequestGuardNoDenyOn5xx pins that only 403 is treated as an
// authorization denial (a 500 is not an authz.deny row).
func TestRequestGuardNoDenyOn5xx(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db)}
	hdl := h.requestGuard("POST /internal/v1/tasks/{id}/start", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks/task-1/start", nil)
	req.SetPathValue("id", "task-1")
	w := httptest.NewRecorder()
	hdl(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected DB calls: %v", err)
	}
}
