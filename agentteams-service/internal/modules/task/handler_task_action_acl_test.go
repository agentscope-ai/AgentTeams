package task

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func taskActionTestRequest(method, path, actorType, actorID, team, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", actorType)
	req.Header.Set("X-Atf-Actor", actorID)
	if team != "" {
		req.Header.Set("X-Atf-Team", team)
	}
	return req
}

// TestAuthorizeTaskActionRoleMatrix pins the A5 review/dispatch role sets on
// top of the task write gate. Review actions accept owner/admin/reviewer and
// dispatch accepts owner/admin; both accept system, scope tasks, and a Team
// Leader actor that already has a project write grant. Contributors, readers
// and Team Leaders without a grant stay denied (non-members hidden as 404).
func TestAuthorizeTaskActionRoleMatrix(t *testing.T) {
	reviewRoles := []string{"owner", "admin", "reviewer"}
	dispatchRoles := []string{"owner", "admin"}
	cases := []struct {
		name      string
		roles     []string
		actorType string
		actorID   string
		team      string
		members   [][2]string
		teams     [][3]string
		wantErr   error
	}{
		{name: "review owner", roles: reviewRoles, actorType: "human", actorID: "alice", members: [][2]string{{"alice", "owner"}}},
		{name: "review admin", roles: reviewRoles, actorType: "human", actorID: "alice", members: [][2]string{{"alice", "admin"}}},
		{name: "review reviewer", roles: reviewRoles, actorType: "human", actorID: "alice", members: [][2]string{{"alice", "reviewer"}}},
		{name: "review contributor denied", roles: reviewRoles, actorType: "human", actorID: "alice", members: [][2]string{{"alice", "contributor"}}, wantErr: ErrForbidden},
		{name: "review reader denied", roles: reviewRoles, actorType: "human", actorID: "alice", members: [][2]string{{"alice", "reader"}}, wantErr: ErrForbidden},
		{name: "review non-member hidden", roles: reviewRoles, actorType: "human", actorID: "outsider", wantErr: ErrACLHidden},
		{name: "review system", roles: reviewRoles, actorType: "system", actorID: "controller"},
		{name: "review team leader with rw grant", roles: reviewRoles, actorType: "leader", actorID: "lead", team: "team-1", teams: [][3]string{{"team-1", "rw"}}},
		{name: "review team leader without grant", roles: reviewRoles, actorType: "leader", actorID: "lead", team: "team-1", wantErr: ErrACLHidden},
		{name: "review team leader with ro grant", roles: reviewRoles, actorType: "leader", actorID: "lead", team: "team-1", teams: [][3]string{{"team-1", "ro"}}, wantErr: ErrForbidden},
		{name: "dispatch owner", roles: dispatchRoles, actorType: "human", actorID: "alice", members: [][2]string{{"alice", "owner"}}},
		{name: "dispatch admin", roles: dispatchRoles, actorType: "human", actorID: "alice", members: [][2]string{{"alice", "admin"}}},
		{name: "dispatch reviewer denied", roles: dispatchRoles, actorType: "human", actorID: "alice", members: [][2]string{{"alice", "reviewer"}}, wantErr: ErrForbidden},
		{name: "dispatch contributor denied", roles: dispatchRoles, actorType: "human", actorID: "alice", members: [][2]string{{"alice", "contributor"}}, wantErr: ErrForbidden},
		{name: "dispatch reader denied", roles: dispatchRoles, actorType: "human", actorID: "alice", members: [][2]string{{"alice", "reader"}}, wantErr: ErrForbidden},
		{name: "dispatch non-member hidden", roles: dispatchRoles, actorType: "human", actorID: "outsider", wantErr: ErrACLHidden},
		{name: "dispatch system", roles: dispatchRoles, actorType: "system", actorID: "controller"},
		{name: "dispatch team leader with rw grant", roles: dispatchRoles, actorType: "leader", actorID: "lead", team: "team-1", teams: [][3]string{{"team-1", "rw"}}},
		{name: "dispatch team leader without grant", roles: dispatchRoles, actorType: "leader", actorID: "lead", team: "team-1", wantErr: ErrACLHidden},
		{name: "dispatch team leader with ro grant", roles: dispatchRoles, actorType: "leader", actorID: "lead", team: "team-1", teams: [][3]string{{"team-1", "ro"}}, wantErr: ErrForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").
				WillReturnRows(taskListMockRows(taskListMockSpec{id: "t1", title: "t", status: "submitted"}))
			expectACLLoad(mock, "p1", "team", tc.members, tc.teams)
			req := taskActionTestRequest(http.MethodPost, "/internal/v1/tasks/t1/reviews", tc.actorType, tc.actorID, tc.team, `{}`)
			err = h.authorizeTaskActionRole(context.Background(), req, "t1", tc.roles...)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestTaskActionRoutesRoleDenials pins that every route covered by the slice
// invokes the role gate: review/accept/reject/reassign deny contributors and
// readers, hide non-members, and hide Team Leaders without a project grant.
func TestTaskActionRoutesRoleDenials(t *testing.T) {
	routes := []struct {
		name, path, body string
	}{
		{name: "review", path: "/internal/v1/tasks/t1/reviews", body: `{"verdict":"pass"}`},
		{name: "accept", path: "/internal/v1/tasks/t1/accept", body: `{}`},
		{name: "reject", path: "/internal/v1/tasks/t1/reject", body: `{}`},
		{name: "reassign", path: "/internal/v1/tasks/t1/reassign", body: `{"assignee_type":"worker","assignee_id":"w2"}`},
	}
	actors := []struct {
		name      string
		actorType string
		actorID   string
		team      string
		members   [][2]string
		teams     [][3]string
		want      int
	}{
		{name: "contributor", actorType: "human", actorID: "alice", members: [][2]string{{"alice", "contributor"}}, want: http.StatusForbidden},
		{name: "reader", actorType: "human", actorID: "alice", members: [][2]string{{"alice", "reader"}}, want: http.StatusForbidden},
		{name: "non-member", actorType: "human", actorID: "outsider", want: http.StatusNotFound},
		{name: "team leader without grant", actorType: "leader", actorID: "lead", team: "team-1", want: http.StatusNotFound},
	}
	for _, rt := range routes {
		for _, ac := range actors {
			t.Run(rt.name+"/"+ac.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
				mux := http.NewServeMux()
				h.RegisterAt(mux, "/internal/v1")
				mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").
					WillReturnRows(taskListMockRows(taskListMockSpec{id: "t1", title: "t", status: "submitted"}))
				expectACLLoad(mock, "p1", "team", ac.members, ac.teams)
				req := taskActionTestRequest(http.MethodPost, rt.path, ac.actorType, ac.actorID, ac.team, rt.body)
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, req)
				if w.Code != ac.want {
					t.Fatalf("status=%d want %d body=%s", w.Code, ac.want, w.Body.String())
				}
				if ac.want == http.StatusNotFound && w.Header().Get("X-Atf-ACL-Hidden") != "1" {
					t.Fatalf("hidden header missing: status=%d body=%s", w.Code, w.Body.String())
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// TestReviewRouteAllowsProjectReviewer exercises the successful review path
// after the role gate and the self-review fence that must still run after it.
func TestReviewRouteAllowsProjectReviewer(t *testing.T) {
	t.Run("reviewer records verdict", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		taskRows := func() *sqlmock.Rows {
			return taskListMockRows(taskListMockSpec{id: "t1", title: "t", status: "submitted", submittedByType: "worker", submittedByID: "w1"})
		}
		mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").WillReturnRows(taskRows())
		expectACLLoad(mock, "p1", "team", [][2]string{{"alice", "reviewer"}}, nil)
		mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").WillReturnRows(taskRows())
		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO task_reviews").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
			WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
		mock.ExpectExec("INSERT INTO task_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()

		req := taskActionTestRequest(http.MethodPost, "/internal/v1/tasks/t1/reviews", "human", "alice", "team-1", `{"verdict":"pass"}`)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"verdict":"pass"`) || !strings.Contains(w.Body.String(), `"reviewer":"human:alice"`) {
			t.Fatalf("body=%s", w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("self review still forbidden", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		taskRows := func() *sqlmock.Rows {
			return taskListMockRows(taskListMockSpec{id: "t1", title: "t", status: "submitted", submittedByType: "human", submittedByID: "alice"})
		}
		mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").WillReturnRows(taskRows())
		expectACLLoad(mock, "p1", "team", [][2]string{{"alice", "reviewer"}}, nil)
		mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").WillReturnRows(taskRows())

		req := taskActionTestRequest(http.MethodPost, "/internal/v1/tasks/t1/reviews", "human", "alice", "team-1", `{"verdict":"pass"}`)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"self_review_forbidden"`) {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

// TestAcceptRoleGatePreservesGates proves that the review/accept role check
// runs before, and does not replace, the protocol review and dependency gates.
func TestAcceptRoleGatePreservesGates(t *testing.T) {
	t.Run("review missing after role passes", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db)), ProtocolEnforce: true}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		taskRows := func() *sqlmock.Rows {
			return taskListMockRows(taskListMockSpec{id: "t1", title: "t", status: "submitted", submittedByType: "worker", submittedByID: "w1"})
		}
		mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").WillReturnRows(taskRows())
		expectACLLoad(mock, "p1", "team", [][2]string{{"alice", "reviewer"}}, nil)
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).WithArgs("t1").WillReturnRows(taskRows())
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*), COALESCE(SUM(CASE WHEN status <> 'completed' THEN 1 ELSE 0 END), 0) FROM tasks WHERE parent_task_id = ?")).
			WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"total", "unfinished"}).AddRow(0, 0))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT review_id, task_id, COALESCE(project_uid,''), verdict, reviewer, COALESCE(note,''), created_at FROM task_reviews WHERE task_id = ?")).
			WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"review_id", "task_id", "project_uid", "verdict", "reviewer", "note", "created_at"}))
		mock.ExpectRollback()

		req := taskActionTestRequest(http.MethodPost, "/internal/v1/tasks/t1/accept", "human", "alice", "team-1", `{"submission_id":"sub1","result_status":"SUCCESS"}`)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"review_missing"`) {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("dependency gate after role passes", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		taskRows := func() *sqlmock.Rows {
			return taskListMockRows(taskListMockSpec{id: "t1", title: "t", status: "submitted", submittedByType: "worker", submittedByID: "w1"})
		}
		mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").WillReturnRows(taskRows())
		expectACLLoad(mock, "p1", "team", [][2]string{{"alice", "reviewer"}}, nil)
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).WithArgs("t1").WillReturnRows(taskRows())
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*), COALESCE(SUM(CASE WHEN status <> 'completed' THEN 1 ELSE 0 END), 0) FROM tasks WHERE parent_task_id = ?")).
			WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"total", "unfinished"}).AddRow(0, 0))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM task_dependencies WHERE task_id = ? AND state <> 'satisfied'")).
			WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectRollback()

		req := taskActionTestRequest(http.MethodPost, "/internal/v1/tasks/t1/accept", "human", "alice", "team-1", `{}`)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"dependency_not_satisfied"`) {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

// TestRejectRouteAllowsProjectReviewer confirms reject is wired to the same
// review role gate: a reviewer reaches the state machine instead of a 403.
func TestRejectRouteAllowsProjectReviewer(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	taskRows := func() *sqlmock.Rows {
		return taskListMockRows(taskListMockSpec{id: "t1", title: "t", status: "planned"})
	}
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").WillReturnRows(taskRows())
	expectACLLoad(mock, "p1", "team", [][2]string{{"alice", "reviewer"}}, nil)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).WithArgs("t1").WillReturnRows(taskRows())
	mock.ExpectRollback()

	req := taskActionTestRequest(http.MethodPost, "/internal/v1/tasks/t1/reject", "human", "alice", "team-1", `{}`)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"invalid_transition"`) {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func expectWorkerClaimSuccess(mock sqlmock.Sqlmock, taskRows func() *sqlmock.Rows) {
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).WithArgs("t1").WillReturnRows(taskRows())
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*), COALESCE(SUM(CASE WHEN status <> 'completed' THEN 1 ELSE 0 END), 0) FROM tasks WHERE parent_task_id = ?")).
		WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"total", "unfinished"}).AddRow(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT status FROM projects WHERE project_uid = ?")).WithArgs("p1").
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("active"))
	mock.ExpectExec("UPDATE tasks SET status = .*").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec("INSERT INTO task_events").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
}

// TestWorkerClaimBindsHolderToAuthenticatedWorker covers holder mismatch and
// match (including deriving the holder from signed claims when omitted).
func TestWorkerClaimBindsHolderToAuthenticatedWorker(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_D78_WORKFLOW_EVENTS", "0")
	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantHolder string
	}{
		{name: "other holder rejected", body: `{"holder_id":"w2"}`, wantStatus: http.StatusForbidden},
		{name: "other holder type rejected", body: `{"holder_type":"human","holder_id":"w1"}`, wantStatus: http.StatusForbidden},
		{name: "self holder allowed", body: `{"holder_id":"w1"}`, wantStatus: http.StatusOK, wantHolder: "w1"},
		{name: "omitted holder binds to caller", body: `{}`, wantStatus: http.StatusOK, wantHolder: "w1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
			mux := http.NewServeMux()
			h.RegisterAt(mux, "/internal/v1")
			taskRows := func() *sqlmock.Rows {
				return taskListMockRows(taskListMockSpec{id: "t1", title: "t", status: "planned"})
			}
			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").WillReturnRows(taskRows())
			expectACLLoad(mock, "p1", "team", nil, [][3]string{{"team-1", "rw"}})
			if tc.wantStatus == http.StatusOK {
				expectWorkerClaimSuccess(mock, taskRows)
			}
			req := taskActionTestRequest(http.MethodPost, "/internal/v1/tasks/t1/claim", "worker", "w1", "team-1", tc.body)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != tc.wantStatus {
				t.Fatalf("status=%d want %d body=%s", w.Code, tc.wantStatus, w.Body.String())
			}
			if tc.wantStatus == http.StatusOK {
				got := decodeTaskView(t, w.Body.Bytes())
				if got.LeaseHolderType != "worker" || got.LeaseHolderID != tc.wantHolder {
					t.Fatalf("lease holder=(%q,%q), want worker/%s", got.LeaseHolderType, got.LeaseHolderID, tc.wantHolder)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestStoreClaimRejectsWorkerHolderMismatch pins the store-level companion
// guard: even a direct Claim call cannot bind a Worker actor to another
// holder. It fails before any database work.
func TestStoreClaimRejectsWorkerHolderMismatch(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewStore(db)
	for _, tc := range []struct {
		name       string
		holderType string
		holderID   string
	}{
		{name: "other holder", holderType: "worker", holderID: "w2"},
		{name: "other holder type", holderType: "human", holderID: "w1"},
		{name: "missing holder", holderType: "worker", holderID: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.Claim(context.Background(), "t1", tc.holderType, tc.holderID, time.Minute, 0, Actor{Type: "worker", ID: "w1"})
			if !errors.Is(err, ErrForbidden) {
				t.Fatalf("err = %v, want ErrForbidden", err)
			}
		})
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func expectWorkerSubmitSuccess(mock sqlmock.Sqlmock, taskRows func() *sqlmock.Rows) {
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).WithArgs("t1").WillReturnRows(taskRows())
	mock.ExpectExec("UPDATE tasks SET status = .*").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM task_reviews WHERE task_id = ?")).WithArgs("t1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("UPDATE tasks SET result_status = .*").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE tasks SET metadata_json = \\? WHERE id = \\?").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec("INSERT INTO task_events").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_checkpoints WHERE task_id = ?")).
		WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_checkpoints")).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT checkpoint_id FROM task_checkpoints WHERE task_id = ? AND kind = 'auto' AND pinned = 0 ORDER BY seq DESC")).
		WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"checkpoint_id"}))
	mock.ExpectCommit()
}

// TestWorkerSubmitRequiresLeaseHolderOrAssignee pins the Worker submit
// ownership rule: the current lease holder and the assignee may submit,
// while an unrelated worker (and an id collision with a different actor type)
// is denied before any state write.
func TestWorkerSubmitRequiresLeaseHolderOrAssignee(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_D78_WORKFLOW_EVENTS", "0")
	cases := []struct {
		name       string
		actorID    string
		spec       taskListMockSpec
		wantStatus int
	}{
		{
			name:    "lease holder",
			actorID: "w1",
			spec: taskListMockSpec{
				id: "t1", title: "t", status: "in_progress",
				leaseHolderType: "worker", leaseHolderID: "w1",
			},
			wantStatus: http.StatusOK,
		},
		{
			name:    "assignee",
			actorID: "w2",
			spec: taskListMockSpec{
				id: "t1", title: "t", status: "in_progress",
				leaseHolderType: "worker", leaseHolderID: "w9",
				assigneeType: "worker", assigneeID: "w2",
			},
			wantStatus: http.StatusOK,
		},
		{
			name:    "stranger",
			actorID: "w3",
			spec: taskListMockSpec{
				id: "t1", title: "t", status: "in_progress",
				leaseHolderType: "worker", leaseHolderID: "w1",
				assigneeType: "worker", assigneeID: "w2",
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name:    "type collision rejected",
			actorID: "w3",
			spec: taskListMockSpec{
				id: "t1", title: "t", status: "in_progress",
				leaseHolderType: "worker", leaseHolderID: "w1",
				assigneeType: "human", assigneeID: "w3",
			},
			wantStatus: http.StatusForbidden,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
			mux := http.NewServeMux()
			h.RegisterAt(mux, "/internal/v1")
			taskRows := func() *sqlmock.Rows { return taskListMockRows(tc.spec) }
			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").WillReturnRows(taskRows())
			expectACLLoad(mock, "p1", "team", nil, [][3]string{{"team-1", "rw"}})
			if tc.wantStatus == http.StatusOK {
				expectWorkerSubmitSuccess(mock, taskRows)
			} else {
				mock.ExpectBegin()
				mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).WithArgs("t1").WillReturnRows(taskRows())
				mock.ExpectRollback()
			}
			req := taskActionTestRequest(http.MethodPost, "/internal/v1/tasks/t1/submit", "worker", tc.actorID, "team-1", `{"submission_id":"sub-1"}`)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != tc.wantStatus {
				t.Fatalf("status=%d want %d body=%s", w.Code, tc.wantStatus, w.Body.String())
			}
			if tc.wantStatus == http.StatusOK {
				got := decodeTaskView(t, w.Body.Bytes())
				if got.Status != "submitted" {
					t.Fatalf("status=%q, want submitted", got.Status)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
