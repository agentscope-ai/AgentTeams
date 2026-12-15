package task

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

const publishEventProjectQuery = "SELECT project_uid, project_key, owner_scope, COALESCE(owner_team_id, ''), name, status, created_by_type, created_by_id, pause_sources_json, version, created_at, updated_at, COALESCE(metadata_json, '{}') FROM projects WHERE project_uid = ?"

func expectPublishEventProject(mock sqlmock.Sqlmock, uid string) {
	mock.ExpectQuery(regexp.QuoteMeta(publishEventProjectQuery)).
		WithArgs(uid).
		WillReturnRows(sqlmock.NewRows([]string{
			"project_uid", "project_key", "owner_scope", "owner_team_id", "name", "status",
			"created_by_type", "created_by_id", "pause_sources_json", "version", "created_at", "updated_at", "metadata_json",
		}).AddRow(uid, "key-"+uid, "team", "team-1", "name-"+uid, "active", "team", "", []byte{}, int64(1), metaNow, metaNow, []byte("{}")))
}

func eventPublishRequest(body, actorType, actorID string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", actorType)
	req.Header.Set("X-Atf-Actor", actorID)
	return req
}

func expectEventOutbox(mock sqlmock.Sqlmock) {
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO task_outbox").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
}

// TestPublishEventNonMemberDenied pins project write on the event publish
// surface: a caller without a project ACL grant cannot write the outbox.
func TestPublishEventNonMemberDenied(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	expectPublishEventProject(mock, "p1")
	expectACLLoad(mock, "p1", "team", nil, nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, eventPublishRequest(`{"event_kind":"project.pause","project_uid":"p1"}`, "human", "outsider"))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d want 404 body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestPublishEventReadOnlyMemberDenied: a role below project write is 403.
func TestPublishEventReadOnlyMemberDenied(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	expectPublishEventProject(mock, "p1")
	expectACLLoad(mock, "p1", "team", [][2]string{{"reader", "reader"}}, nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, eventPublishRequest(`{"event_kind":"project.pause","project_uid":"p1"}`, "human", "reader"))
	if w.Code != http.StatusForbidden {
		t.Fatalf("status=%d want 403 body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestPublishEventMemberWriteAllowed: a project contributor may publish.
func TestPublishEventMemberWriteAllowed(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	expectPublishEventProject(mock, "p1")
	expectACLLoad(mock, "p1", "team", [][2]string{{"writer", "contributor"}}, nil)
	expectEventOutbox(mock)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, eventPublishRequest(`{"event_kind":"project.pause","project_uid":"p1"}`, "human", "writer"))
	if w.Code != http.StatusCreated {
		t.Fatalf("status=%d want 201 body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestPublishEventSystemAllowed: the controller/dual-write system claim keeps
// publishing without an ACL lookup.
func TestPublishEventSystemAllowed(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	expectPublishEventProject(mock, "p1")
	expectEventOutbox(mock)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, eventPublishRequest(`{"event_kind":"project.pause","project_uid":"p1"}`, "system", "controller-signal"))
	if w.Code != http.StatusCreated {
		t.Fatalf("status=%d want 201 body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestPublishEventRejectsTaskFromAnotherProject: the task must belong to the
// published project; a cross-project task id is hidden instead of attached.
func TestPublishEventRejectsTaskFromAnotherProject(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	expectPublishEventProject(mock, "p1")
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id = ?").
		WithArgs("task-1").
		WillReturnRows(taskRow("planned", 1))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, eventPublishRequest(`{"event_kind":"project.pause","project_uid":"p1","task_id":"task-1"}`, "system", "controller-signal"))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d want 404 body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
