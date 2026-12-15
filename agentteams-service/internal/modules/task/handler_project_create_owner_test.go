package task

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestCreateProjectOwnerMustBeProjectedHuman(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT h.human_uid, h.username FROM humans h LEFT JOIN human_deletions d ON d.human_uid = h.human_uid")).
		WithArgs("worker-x", "worker-x").
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}))
	store := NewStore(nil)
	store.Res = db
	h := &Handler{Store: store}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/projects", strings.NewReader(`{
		"project_key":"p1","name":"P1","owner_scope":"team","owner_team_id":"team-1",
		"project_room_id":"!r:matrix","project_room_kind":"project_room","owner_human_uid":"worker-x"
	}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "controller")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"owner_must_be_human"`) {
		t.Fatalf("status/body = %d %s, want 400 owner_must_be_human", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
