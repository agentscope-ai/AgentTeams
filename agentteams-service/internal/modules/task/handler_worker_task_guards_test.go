package task

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestWorkerTaskCommandBoundary pins the 13/21 §4.2 action-role boundary at
// the service layer: Workers may keep their own lifecycle commands, while
// humans and leaders are not blocked by the Worker guard.
func TestWorkerTaskCommandBoundary(t *testing.T) {
	workerDenied := []string{"assign", "reassign", "accept", "reject", "complete", "cancel"}
	workerAllowed := []string{"prepare", "claim", "submit", "block"}

	for _, command := range workerDenied {
		if workerTaskCommandAllowed("worker", command) {
			t.Errorf("worker command %q should be denied", command)
		}
		for _, actorType := range []string{"human", "leader", "manager", "system"} {
			if !workerTaskCommandAllowed(actorType, command) {
				t.Errorf("%s command %q should remain allowed", actorType, command)
			}
		}
	}
	for _, command := range workerAllowed {
		if !workerTaskCommandAllowed("worker", command) {
			t.Errorf("worker command %q should remain allowed", command)
		}
	}
	for _, actorType := range []string{"human", "leader", "manager", "system"} {
		if !workerTaskCreateAllowed(actorType) {
			t.Errorf("%s task creation should not be blocked by the Worker guard", actorType)
		}
	}
	if workerTaskCreateAllowed("worker") {
		t.Fatal("worker task creation must fail closed while task:create is unimplemented")
	}
}

// TestCreateTaskWorkerFailsClosed covers both project and standalone creates:
// no store query or standalone project may happen before the 403.
func TestCreateTaskWorkerFailsClosed(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "project task", body: `{"title":"t","project_uid":"p1"}`},
		{name: "standalone task", body: `{"title":"t","standalone":true,"team_id":"team-1"}`},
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

			req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Atf-Actor-Type", "worker")
			req.Header.Set("X-Atf-Actor", "w1")
			req.Header.Set("X-Atf-Team", "team-1")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), `"code":"forbidden"`) {
				t.Fatalf("body=%s", w.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestWorkerTaskActionsForbidden exercises each guarded entry point with a
// Worker that still holds project write through its team grant. Only the
// authorizeTask lookup may run; the command must be rejected before any
// reassign or transition write.
func TestWorkerTaskActionsForbidden(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		body   string
		status string
	}{
		{name: "reassign", path: "/internal/v1/tasks/t1/reassign", body: `{"assignee_type":"worker","assignee_id":"w2"}`, status: "assigned"},
		{name: "assign", path: "/internal/v1/tasks/t1/assign", body: `{}`, status: "planned"},
		{name: "accept", path: "/internal/v1/tasks/t1/accept", body: `{}`, status: "submitted"},
		{name: "reject", path: "/internal/v1/tasks/t1/reject", body: `{}`, status: "submitted"},
		{name: "complete", path: "/internal/v1/tasks/t1/complete", body: `{"report":"done"}`, status: "in_progress"},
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

			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").
				WillReturnRows(taskListMockRows(taskListMockSpec{id: "t1", title: "t", status: tc.status}))
			expectACLLoad(mock, "p1", "team", nil, [][3]string{{"team-1", "rw"}})

			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Atf-Actor-Type", "worker")
			req.Header.Set("X-Atf-Actor", "w1")
			req.Header.Set("X-Atf-Team", "team-1")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), `"code":"forbidden"`) {
				t.Fatalf("body=%s", w.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestReassignAllowedForHumanAndLeader verifies the Worker guard does not
// widen into human/leader project roles: both still execute reassign through
// their existing project ACL grant.
func TestReassignAllowedForHumanAndLeader(t *testing.T) {
	cases := []struct {
		name      string
		actorType string
		actorID   string
		teamID    string
		members   [][2]string
		teams     [][3]string
	}{
		{
			name: "human contributor", actorType: "human", actorID: "h1", teamID: "team-1",
			members: [][2]string{{"h1", "contributor"}},
		},
		{
			name: "team leader", actorType: "leader", actorID: "l1", teamID: "team-1",
			teams: [][3]string{{"team-1", "rw"}},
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

			taskRows := func() *sqlmock.Rows {
				return taskListMockRows(taskListMockSpec{
					id: "t1", title: "t", status: "assigned", assigneeType: "worker", assigneeID: "w1",
				})
			}
			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").WillReturnRows(taskRows())
			expectACLLoad(mock, "p1", "team", tc.members, tc.teams)
			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").WillReturnRows(taskRows())
			mock.ExpectBegin()
			mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET assignee_type = ?, assignee_id = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?")).
				WithArgs("worker", "w2", sqlmock.AnyArg(), "t1", int64(1)).
				WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
				WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
			mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectCommit()

			req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks/t1/reassign",
				strings.NewReader(`{"assignee_type":"worker","assignee_id":"w2"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Atf-Actor-Type", tc.actorType)
			req.Header.Set("X-Atf-Actor", tc.actorID)
			req.Header.Set("X-Atf-Team", tc.teamID)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			got := decodeTaskView(t, w.Body.Bytes())
			if got.AssigneeType != "worker" || got.AssigneeID != "w2" {
				t.Fatalf("assignee=(%q,%q), want worker/w2", got.AssigneeType, got.AssigneeID)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestAssignAllowedForHumanAndLeader pins the transition guard's allow side:
// a human or leader with project write can still run the assign action.
func TestAssignAllowedForHumanAndLeader(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_D78_WORKFLOW_EVENTS", "0")
	cases := []struct {
		name      string
		actorType string
		actorID   string
		teamID    string
		members   [][2]string
		teams     [][3]string
	}{
		{
			name: "human contributor", actorType: "human", actorID: "h1", teamID: "team-1",
			members: [][2]string{{"h1", "contributor"}},
		},
		{
			name: "team leader", actorType: "leader", actorID: "l1", teamID: "team-1",
			teams: [][3]string{{"team-1", "rw"}},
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

			taskRows := func() *sqlmock.Rows {
				return taskListMockRows(taskListMockSpec{id: "t1", title: "t", status: "planned"})
			}
			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").WillReturnRows(taskRows())
			expectACLLoad(mock, "p1", "team", tc.members, tc.teams)
			mock.ExpectBegin()
			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).WithArgs("t1").WillReturnRows(taskRows())
			mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET status = ?, version = version + 1, updated_at = ?, submission_id = COALESCE(?, submission_id), blocked_reason = COALESCE(?, blocked_reason), lease_id = NULL, lease_holder_type = NULL, lease_holder_id = NULL, lease_until = NULL WHERE id = ? AND version = ?")).
				WithArgs("assigned", sqlmock.AnyArg(), nil, nil, "t1", int64(1)).
				WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
				WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
			mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_checkpoints WHERE task_id = ?")).
				WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
			mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_checkpoints")).WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectQuery(regexp.QuoteMeta("SELECT checkpoint_id FROM task_checkpoints WHERE task_id = ? AND kind = 'auto' AND pinned = 0 ORDER BY seq DESC")).
				WithArgs("t1").WillReturnRows(sqlmock.NewRows([]string{"checkpoint_id"}))
			mock.ExpectCommit()

			req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks/t1/assign", strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Atf-Actor-Type", tc.actorType)
			req.Header.Set("X-Atf-Actor", tc.actorID)
			req.Header.Set("X-Atf-Team", tc.teamID)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if got := decodeTaskView(t, w.Body.Bytes()); got.Status != "assigned" {
				t.Fatalf("status=%q, want assigned", got.Status)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestTaskListWorkerTeamScopeStatus pins D11/A1 list visibility: the Worker's
// own team filter still lists its self-related task, a foreign team filter is
// hidden, and an unfiltered list stays forbidden.
func TestTaskListWorkerTeamScopeStatus(t *testing.T) {
	t.Run("own team visible", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")

		mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE 1=1 AND team_id = ?"+taskListSelfRelationSQL+" ORDER BY updated_at DESC, id DESC LIMIT ?")).
			WithArgs("team-1", "w1", "worker", "w1", "worker", "w1", "worker", 50).
			WillReturnRows(taskListMockRows(
				taskListMockSpec{id: "t-self", title: "own", creatorType: "worker", creatorID: "w1"},
				taskListMockSpec{id: "t-other", title: "SECRET", creatorType: "human", creatorID: "h-other"},
			))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, taskListRequest("?team_id=team-1", "worker", "w1", "team-1"))
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		got := taskListBody(t, w.Body.Bytes())
		if _, ok := got["t-self"]; !ok {
			t.Fatalf("own task missing: %v", got)
		}
		if _, ok := got["t-other"]; ok {
			t.Fatalf("worker list leaked another principal's task: %v", got)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("foreign team hidden", func(t *testing.T) {
		db, _, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, taskListRequest("?team_id=team-other", "worker", "w1", "team-1"))
		if w.Code != http.StatusNotFound {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if w.Header().Get("X-Atf-ACL-Hidden") != "1" {
			t.Fatalf("missing ACL-hidden marker: headers=%v", w.Header())
		}
	})

	t.Run("unfiltered forbidden", func(t *testing.T) {
		db, _, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, taskListRequest("", "worker", "w1", "team-1"))
		if w.Code != http.StatusForbidden {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	})
}

// TestTaskListHumanTeamFilterMismatchStillForbidden keeps the non-Worker
// side unchanged: the Worker hiding rule is not a general list policy.
func TestTaskListHumanTeamFilterMismatchStillForbidden(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, taskListRequest("?team_id=team-other", "human", "h1", "team-1"))
	if w.Code != http.StatusForbidden {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}
