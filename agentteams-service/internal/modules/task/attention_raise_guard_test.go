package task

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// The #1506 decision-options guard runs at raise time, before the
// transaction: a zero Store (nil DB) proves the rejection precedes any write.
func TestRequestAttentionDecisionWithoutOptionsRejectedWhenEnforced(t *testing.T) {
	store := &Store{}
	ctx := context.Background()

	_, err := store.RequestAttention(ctx, "task-1",
		AttentionRequest{Kind: "decision", Question: "pick one"},
		Actor{Type: "worker", ID: "w1"}, true)
	if !errors.Is(err, ErrAttentionOptionsInvalid) {
		t.Fatalf("err=%v, want ErrAttentionOptionsInvalid", err)
	}
	if !strings.Contains(err.Error(), "request_attention kind=decision requires options[]") {
		t.Fatalf("error message = %q, want the decision options[] guidance", err.Error())
	}
	// Existing module mapping: invalid attention options are a 400
	// invalid_request.
	w := httptest.NewRecorder()
	writeTaskError(w, err)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"code":"invalid_request"`) {
		t.Fatalf("http mapping = %d %s, want 400 invalid_request", w.Code, w.Body.String())
	}
}

// expectAttentionRaiseCreated wires the transaction of a new, non-reused
// attention record created by RequestAttention for kind on task-1.
func expectAttentionRaiseCreated(mock sqlmock.Sqlmock, kind string) {
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).
		WithArgs("task-1").
		WillReturnRows(taskRow("assigned", 1))
	mock.ExpectQuery(regexp.QuoteMeta("FROM attention_records WHERE task_id = ? AND kind = ? ORDER BY created_at DESC LIMIT 1 FOR UPDATE")).
		WithArgs("task-1", kind).
		WillReturnRows(sqlmock.NewRows(strings.Split(attentionColumns, ", ")))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*)+1 FROM attention_records WHERE task_id = ? AND kind = ?")).
		WithArgs("task-1", kind).
		WillReturnRows(sqlmock.NewRows([]string{"attempt"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO attention_records")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).
		WillReturnResult(sqlmock.NewResult(2, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).
		WillReturnResult(sqlmock.NewResult(3, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(4, 1))
	mock.ExpectCommit()
}

func TestRequestAttentionDecisionOptionsGuard(t *testing.T) {
	cases := []struct {
		name    string
		req     AttentionRequest
		enforce bool
	}{
		{
			name:    "decision with options while enforced is accepted",
			req:     AttentionRequest{Kind: "decision", Question: "pick one", Options: []AttentionOption{{ID: "opt1", Label: "Go"}}},
			enforce: true,
		},
		{
			name:    "decision without options while not enforced keeps old behavior",
			req:     AttentionRequest{Kind: "decision", Question: "pick one"},
			enforce: false,
		},
		{
			name:    "approval without options while enforced is unaffected",
			req:     AttentionRequest{Kind: "approval", Question: "approve?"},
			enforce: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENTTEAMS_SERVICE_D78_WORKFLOW_EVENTS", "0")
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			store := fixedStore(t, db)
			expectAttentionRaiseCreated(mock, tc.req.Kind)

			res, err := store.RequestAttention(context.Background(), "task-1", tc.req,
				Actor{Type: "worker", ID: "w1"}, tc.enforce)
			if err != nil {
				t.Fatalf("RequestAttention err=%v, want accepted", err)
			}
			if res.Record == nil || res.Record.AttentionID == "" || res.Record.Kind != tc.req.Kind {
				t.Fatalf("record = %+v, want a created %s record", res.Record, tc.req.Kind)
			}
			if res.Reused {
				t.Fatal("new raise reused an existing record")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// An explicit resolved=true close answers the record it closes; it is exempt
// from the options guard in both switch states, so a legacy decision record
// without options stays answerable (ErrAttentionNotFound here: the mock has
// no open record, which proves the call passed the raise-time guard).
func TestRequestAttentionExplicitCloseExemptFromDecisionOptionsGuard(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_D78_WORKFLOW_EVENTS", "0")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := fixedStore(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).
		WithArgs("task-1").
		WillReturnRows(taskRow("assigned", 1))
	mock.ExpectQuery(regexp.QuoteMeta("FROM attention_records WHERE task_id = ? AND kind = ? ORDER BY created_at DESC LIMIT 1 FOR UPDATE")).
		WithArgs("task-1", "decision").
		WillReturnRows(sqlmock.NewRows(strings.Split(attentionColumns, ", ")))
	mock.ExpectRollback()

	_, err = store.RequestAttention(context.Background(), "task-1",
		AttentionRequest{Kind: "decision", Resolved: true},
		Actor{Type: "human", ID: "alice"}, true)
	if errors.Is(err, ErrAttentionOptionsInvalid) {
		t.Fatalf("explicit close was rejected by the options guard: %v", err)
	}
	if !errors.Is(err, ErrAttentionNotFound) {
		t.Fatalf("err=%v, want ErrAttentionNotFound (past the guard, no open record)", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
