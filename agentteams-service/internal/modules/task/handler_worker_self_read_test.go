package task

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func workerTaskGetRequest(id, actorType, actorID, teamID string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/tasks/"+id, nil)
	req.Header.Set("X-Atf-Actor-Type", actorType)
	req.Header.Set("X-Atf-Actor", actorID)
	if teamID != "" {
		req.Header.Set("X-Atf-Team", teamID)
	}
	return req
}

func decodeTaskView(t *testing.T, body []byte) taskView {
	t.Helper()
	var v taskView
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode task view: %v (%s)", err, body)
	}
	return v
}

// TestGetTaskWorkerSelfReadWithoutProjectACL pins D11 detail (15:188): a
// Worker can read its own created/assigned/leased task even when the project
// has no ACL grant. AuthorizeTask returns before any project ACL load, so the
// test deliberately sets no ACL query expectation.
func TestGetTaskWorkerSelfReadWithoutProjectACL(t *testing.T) {
	cases := []struct {
		name string
		spec taskListMockSpec
	}{
		{
			name: "created",
			spec: taskListMockSpec{id: "t1", title: "own created", creatorType: "worker", creatorID: "w1"},
		},
		{
			name: "assigned",
			spec: taskListMockSpec{id: "t1", title: "own assigned", assigneeType: "worker", assigneeID: "w1"},
		},
		{
			name: "leased",
			spec: taskListMockSpec{id: "t1", title: "own leased", leaseHolderType: "worker", leaseHolderID: "w1"},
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

			// One read for authorizeTask, one for the handler's response.
			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").
				WillReturnRows(taskListMockRows(tc.spec))
			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").
				WillReturnRows(taskListMockRows(tc.spec))

			w := httptest.NewRecorder()
			mux.ServeHTTP(w, workerTaskGetRequest("t1", "worker", "w1", "team-1"))
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if got := decodeTaskView(t, w.Body.Bytes()); got.ID != "t1" {
				t.Fatalf("task id = %q, want t1", got.ID)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestGetTaskWorkerUnrelatedWithoutProjectACLHidden: the self-read exception
// must not expose another principal's task; the ACL-hidden 404 marker stays.
func TestGetTaskWorkerUnrelatedWithoutProjectACLHidden(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").
		WillReturnRows(taskListMockRows(taskListMockSpec{
			id: "t1", title: "SECRET-OTHER", creatorType: "human", creatorID: "h-other",
			assigneeType: "human", assigneeID: "h-other",
		}))
	expectACLLoad(mock, "p1", "team", nil, nil)

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, workerTaskGetRequest("t1", "worker", "w1", "team-1"))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Atf-ACL-Hidden") != "1" {
		t.Fatalf("missing ACL-hidden marker: %v", w.Header())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestGetTaskNonWorkerWithoutProjectACLHidden keeps the read exception
// Worker-only: Human/Leader/Manager still need the project ACL.
func TestGetTaskNonWorkerWithoutProjectACLHidden(t *testing.T) {
	cases := []struct {
		name      string
		actorType string
		actorID   string
	}{
		{name: "human", actorType: "human", actorID: "h1"},
		{name: "leader", actorType: "leader", actorID: "l1"},
		{name: "manager", actorType: "manager", actorID: "m1"},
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
				WillReturnRows(taskListMockRows(taskListMockSpec{
					id: "t1", title: "unrelated", assigneeType: "worker", assigneeID: "w1",
				}))
			expectACLLoad(mock, "p1", "team", nil, nil)

			w := httptest.NewRecorder()
			mux.ServeHTTP(w, workerTaskGetRequest("t1", tc.actorType, tc.actorID, "team-1"))
			if w.Code != http.StatusNotFound {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestGetTaskWorkerProjectMemberReadsUnrelatedViaACL: a Worker that is in the
// project through a team grant still reads project tasks via the normal ACL.
func TestGetTaskWorkerProjectMemberReadsUnrelatedViaACL(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	spec := taskListMockSpec{
		id: "t1", title: "project member visible", creatorType: "human", creatorID: "h-other",
		assigneeType: "human", assigneeID: "h-other",
	}
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").
		WillReturnRows(taskListMockRows(spec))
	expectACLLoad(mock, "p1", "team", nil, [][3]string{{"team-1", "ro"}})
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").
		WillReturnRows(taskListMockRows(spec))

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, workerTaskGetRequest("t1", "worker", "w1", "team-1"))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if got := decodeTaskView(t, w.Body.Bytes()); got.ID != "t1" {
		t.Fatalf("task id = %q, want t1", got.ID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestGetTaskPositiveControls keeps the normal ACL read paths working for
// non-Workers (admin bypass, human direct reader, leader team grant).
func TestGetTaskPositiveControls(t *testing.T) {
	cases := []struct {
		name      string
		actorType string
		actorID   string
		members   [][2]string
		teams     [][3]string
	}{
		{name: "admin", actorType: "system", actorID: "svc"},
		{name: "human direct reader", actorType: "human", actorID: "h1", members: [][2]string{{"h1", "reader"}}},
		{name: "leader team grant", actorType: "leader", actorID: "l1", teams: [][3]string{{"team-1", "rw"}}},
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

			spec := taskListMockSpec{
				id: "t1", title: "visible", creatorType: "human", creatorID: "h-other",
				assigneeType: "human", assigneeID: "h-other",
			}
			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").
				WillReturnRows(taskListMockRows(spec))
			expectACLLoad(mock, "p1", "team", tc.members, tc.teams)
			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").
				WillReturnRows(taskListMockRows(spec))

			w := httptest.NewRecorder()
			mux.ServeHTTP(w, workerTaskGetRequest("t1", tc.actorType, tc.actorID, "team-1"))
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestAuthorizeTaskWorkerSelfReadIsReadOnly proves the self-read exception is
// scoped to reads: a write on the same self-related task still needs the
// project ACL (hidden without a grant, accepted with rw).
func TestAuthorizeTaskWorkerSelfReadIsReadOnly(t *testing.T) {
	task := &Task{ID: "t1", ProjectUID: "p1", AssigneeType: "worker", AssigneeID: "w1"}
	caller := Caller{ActorType: "worker", ActorID: "w1", TeamUID: "team-1"}
	if err := (&ACLEvaluator{}).AuthorizeTask(context.Background(), task, caller, false); err != nil {
		t.Fatalf("self read without ACL: %v", err)
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e := NewACLEvaluator(NewStore(db))
	expectACLLoad(mock, "p1", "team", nil, nil)
	if err := e.AuthorizeTask(context.Background(), task, caller, true); !errors.Is(err, ErrACLHidden) {
		t.Fatalf("self write without ACL = %v, want ErrACLHidden", err)
	}
	expectACLLoad(mock, "p1", "team", nil, [][3]string{{"team-1", "rw"}})
	if err := e.AuthorizeTask(context.Background(), task, caller, true); err != nil {
		t.Fatalf("self write with rw grant: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTaskListWorkerProjectFilterWithoutACLReturnsOwn(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	expectProjectRow(mock, "p1")
	expectACLLoad(mock, "p1", "team", nil, nil)
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE 1=1 AND project_uid = ?"+taskListSelfRelationSQL+" ORDER BY updated_at DESC, id DESC LIMIT ?")).
		WithArgs("p1", "w1", "worker", "w1", "worker", "w1", "worker", 50).
		WillReturnRows(taskListMockRows(
			taskListMockSpec{id: "t-self", title: "self visible", assigneeType: "worker", assigneeID: "w1"},
			taskListMockSpec{id: "t-other", title: "SECRET-OTHER", creatorType: "human", creatorID: "h-other", assigneeType: "human", assigneeID: "h-other"},
		))

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, taskListRequest("?project_uid=p1", "worker", "w1", "team-1"))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	got := taskListBody(t, w.Body.Bytes())
	if _, ok := got["t-self"]; !ok {
		t.Fatalf("self task missing: %v", got)
	}
	if _, ok := got["t-other"]; ok {
		t.Fatalf("worker project list leaked another task: %v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTaskListWorkerTeamFilterWithoutACLReturnsOwn(t *testing.T) {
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
			taskListMockSpec{id: "t-self", title: "self visible", creatorType: "worker", creatorID: "w1"},
			taskListMockSpec{id: "t-other", title: "SECRET-OTHER", creatorType: "human", creatorID: "h-other", assigneeType: "human", assigneeID: "h-other"},
		))
	// The self-related row passes AuthorizeTask through the D11 read
	// exception, so no project ACL query is needed for it.

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, taskListRequest("?team_id=team-1", "worker", "w1", "team-1"))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	got := taskListBody(t, w.Body.Bytes())
	if _, ok := got["t-self"]; !ok {
		t.Fatalf("self task missing: %v", got)
	}
	if _, ok := got["t-other"]; ok {
		t.Fatalf("worker team list leaked another task: %v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestTaskListWorkerCrossTeamFilterHidden pins D11/21 decision 3: a Worker
// filtering the task list to a team it does not belong to gets the same
// hidden 404 as a missing team, so team existence is not probeable.
func TestTaskListWorkerCrossTeamFilterHidden(t *testing.T) {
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
}

// TestTaskListWorkerUnfilteredStillForbidden records the decided boundary:
// D11 narrows Worker lists but does not add an unfiltered "my tasks" endpoint;
// A1's non-admin unfiltered-list denial stays in place until design says
// otherwise.
func TestTaskListWorkerUnfilteredStillForbidden(t *testing.T) {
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
}
