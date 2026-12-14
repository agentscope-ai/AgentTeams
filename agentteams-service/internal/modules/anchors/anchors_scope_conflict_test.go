package anchors

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
)

// TestUpsertScopeTakenPrecheck: a scope owned by another anchor is a
// conflict (409 upstream), never a silent overwrite (Minor 8).
func TestUpsertScopeTakenPrecheck(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("SELECT anchor_type, anchor_id FROM pc_anchors").
		WithArgs("scp_1").
		WillReturnRows(sqlmock.NewRows([]string{"anchor_type", "anchor_id"}).AddRow("human", "someone-else"))
	s := &Store{DB: db, Now: func() time.Time { return time.Unix(1700000000, 0).UTC() }}
	_, err = s.Upsert(context.Background(), Anchor{Type: Project, ID: "prj_1", PCScopeID: "scp_1"})
	if !errors.Is(err, ErrScopeTaken) {
		t.Fatalf("err = %v, want ErrScopeTaken", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestUpsertScopeTaken1062Backstop: if the pre-check wins the race but the
// engine still surfaces 1062, the store reports the same sentinel.
func TestUpsertScopeTaken1062Backstop(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("SELECT anchor_type, anchor_id FROM pc_anchors").
		WithArgs("scp_1").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("INSERT INTO pc_anchors").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry for key uk_pc_anchors_scope"})
	s := &Store{DB: db, Now: func() time.Time { return time.Unix(1700000000, 0).UTC() }}
	_, err = s.Upsert(context.Background(), Anchor{Type: Project, ID: "prj_1", PCScopeID: "scp_1"})
	if !errors.Is(err, ErrScopeTaken) {
		t.Fatalf("err = %v, want ErrScopeTaken", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

type envBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// TestUpsertHTTPErrorMapping: 409 uses the frozen already_exists code;
// DB errors answer 500 without echoing the driver error text.
func TestUpsertHTTPErrorMapping(t *testing.T) {
	body := `{"anchor_type":"project","anchor_id":"prj_1","pc_scope_id":"scp_1"}`

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("SELECT anchor_type, anchor_id FROM pc_anchors").
		WithArgs("scp_1").
		WillReturnRows(sqlmock.NewRows([]string{"anchor_type", "anchor_id"}).AddRow("human", "someone-else"))
	h := &Handler{Store: &Store{DB: db}}
	rec := httptest.NewRecorder()
	h.UpsertHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/v1/mem/anchors", strings.NewReader(body)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflict = %d, want 409", rec.Code)
	}
	var e envBody
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || e.Code != "already_exists" {
		t.Fatalf("envelope = %+v, %v", e, err)
	}

	db2, mock2, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	mock2.ExpectQuery("SELECT anchor_type, anchor_id FROM pc_anchors").
		WillReturnError(errors.New("boom: sql: no rows in result"))
	h2 := &Handler{Store: &Store{DB: db2}}
	rec2 := httptest.NewRecorder()
	h2.UpsertHTTP(rec2, httptest.NewRequest(http.MethodPost, "/internal/v1/mem/anchors", strings.NewReader(body)))
	if rec2.Code != http.StatusInternalServerError {
		t.Fatalf("db error = %d, want 500", rec2.Code)
	}
	var e2 envBody
	if err := json.Unmarshal(rec2.Body.Bytes(), &e2); err != nil || e2.Code != "internal" {
		t.Fatalf("envelope = %+v, %v", e2, err)
	}
	if strings.Contains(rec2.Body.String(), "boom") {
		t.Fatalf("driver error leaked into response: %s", rec2.Body.String())
	}
}
