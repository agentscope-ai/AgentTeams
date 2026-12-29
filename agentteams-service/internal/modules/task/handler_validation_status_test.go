package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestValidationErrorsReturn400 verifies that field-level validation failures
// map to 400 invalid_request via the ErrInvalidRequest sentinel instead of
// falling through to 500 internal. Every case below must reject before any
// DB access; the empty sqlmock expectation set enforces that.
func TestValidationErrorsReturn400(t *testing.T) {
	cases := []struct {
		name string
		path string
		body string
	}{
		{"template missing key", "/internal/v1/workflows/templates", "{\"name\":\"t\"}"},
		{"template invalid json", "/internal/v1/workflows/templates", "{bad json"},
		// Loop creation is frozen (410 Gone, TestLoopsWriteFrozen); its
		// field validation no longer runs before the freeze gate.
		{"checkpoint invalid kind", "/internal/v1/tasks/task-1/checkpoints", "{\"kind\":\"bogus\"}"},

		{"project invalid json", "/internal/v1/projects", "{bad json"},
		{"project missing uid key name", "/internal/v1/projects", "{\"owner_scope\":\"team\"}"},
	}
	// The unblock kind validation is reachable only through the upsert path
	// (block transition), not the POST /unblock read route; test it directly.
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectBegin()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := upsertUnblockConditionTx(context.Background(), tx, "task-1", "bogus", "x", time.Time{}, time.Now()); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("want ErrInvalidRequest, got %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Unique-key violation (1062) maps to 409 conflict, not 500 internal.
	db2, mock2, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	mock2.ExpectBegin()
	mock2.ExpectQuery("SELECT current_version FROM workflow_templates WHERE template_id = ?").
		WithArgs("dup-tpl").
		WillReturnRows(sqlmock.NewRows([]string{"current_version"}))
	mock2.ExpectExec("INSERT INTO workflow_templates").
		WillReturnError(fmt.Errorf("Error 1062 (23000): Duplicate entry 'global---dup' for key 'uk_workflow_templates_key'"))
	mock2.ExpectRollback()
	h2 := &Handler{Store: NewStore(db2)}
	mux2 := http.NewServeMux()
	h2.RegisterAt(mux2, "/internal/v1")
	req2 := httptest.NewRequest(http.MethodPost, "/internal/v1/workflows/templates", strings.NewReader("{\"template_id\":\"dup-tpl\",\"key\":\"dup\",\"name\":\"dup\"}"))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Atf-Actor-Type", "system")
	req2.Header.Set("X-Atf-Actor", "svc-test")
	w2 := httptest.NewRecorder()
	mux2.ServeHTTP(w2, req2)
	if w2.Code != http.StatusConflict {
		t.Fatalf("want 409 for duplicate key, got %d, body=%s", w2.Code, w2.Body.String())
	}
	if !strings.Contains(w2.Body.String(), "conflict") {
		t.Fatalf("want code conflict, body=%s", w2.Body.String())
	}
	// Upsert with no definition defaults to '{}' (mirrors read-path
	// COALESCE) instead of hitting the NOT NULL column.
	db3, mock3, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	mock3.ExpectBegin()
	mock3.ExpectQuery("SELECT current_version FROM workflow_templates WHERE template_id = ?").
		WithArgs("v43-nod").
		WillReturnError(sql.ErrNoRows)
	mock3.ExpectExec("INSERT INTO workflow_templates").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock3.ExpectExec("INSERT INTO workflow_template_versions").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock3.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
	mock3.ExpectCommit()
	mock3.ExpectQuery("SELECT template_id, template_key, name, scope, current_version FROM workflow_templates WHERE template_id = ?").
		WithArgs("v43-nod").
		WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version"}).
			AddRow("v43-nod", "v43-nod", "v43 nod", "global", 1))
	mock3.ExpectQuery("SELECT COALESCE\\(definition_json").
		WillReturnRows(sqlmock.NewRows([]string{"definition"}).AddRow([]byte("{}")))
	h3 := &Handler{Store: NewStore(db3)}
	mux3 := http.NewServeMux()
	h3.RegisterAt(mux3, "/internal/v1")
	req3 := httptest.NewRequest(http.MethodPost, "/internal/v1/workflows/templates", strings.NewReader("{\"template_id\":\"v43-nod\",\"key\":\"v43-nod\",\"name\":\"v43 nod\"}"))
	req3.Header.Set("Content-Type", "application/json")
	req3.Header.Set("X-Atf-Actor-Type", "system")
	req3.Header.Set("X-Atf-Actor", "svc-test")
	w3 := httptest.NewRecorder()
	mux3.ServeHTTP(w3, req3)
	if w3.Code != http.StatusOK {
		t.Fatalf("want 200 for definition-less upsert, got %d, body=%s", w3.Code, w3.Body.String())
	}
	if !strings.Contains(w3.Body.String(), "v43-nod") {
		t.Fatalf("want template_id echoed, body=%s", w3.Body.String())
	}
	if err := mock3.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			h := &Handler{Store: NewStore(db)}
			mux := http.NewServeMux()
			h.RegisterAt(mux, "/internal/v1")
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Atf-Actor-Type", "system")
			req.Header.Set("X-Atf-Actor", "svc-test")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("want 400, got %d, body=%s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "invalid_request") {
				t.Fatalf("want code invalid_request, body=%s", w.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

// TestStateConflictErrorsReturn409 verifies that state-precondition failures
// (operation valid in shape, target not in the required state) map to 409
// conflict via the ErrStateConflict sentinel, preserving the wire text —
// mirroring the existing 409 codes (review_missing, submission_conflict, ...).
func TestStateConflictErrorsReturn409(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"review non-submitted task", stateConflict(fmt.Sprintf("task: review %q: invalid transition (status %s)", "t1", "in_progress"))},
		{"checkpoint restore non-blocked", stateConflict("task: checkpoint restore can only change blocked status")},
		{"rollback incomplete batch", stateConflict("task: rollback requires a completed batch")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !errors.Is(tc.err, ErrStateConflict) {
				t.Fatalf("sentinel wrap broken")
			}
			w := httptest.NewRecorder()
			writeTaskError(w, tc.err)
			if w.Code != http.StatusConflict {
				t.Fatalf("want 409, got %d, body=%s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), "conflict") {
				t.Fatalf("want code conflict, body=%s", w.Body.String())
			}
			var out struct {
				Error struct{ Code, Message string } `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if out.Error.Message != tc.err.Error() {
				t.Fatalf("wire text changed: want %q got %q", tc.err.Error(), out.Error.Message)
			}
		})
	}
}
