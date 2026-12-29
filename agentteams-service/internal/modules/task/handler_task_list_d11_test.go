package task

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// taskListSelfRelationSQL mirrors the D11 Worker list predicate built by
// Store.List. Keeping it in one test constant makes a change to the SQL
// filter visible to every handler-level list test.
const taskListSelfRelationSQL = " AND ((creator_id = ? AND COALESCE(creator_type,'') IN ('', ?)) OR (assignee_id = ? AND COALESCE(assignee_type,'') IN ('', ?)) OR (lease_holder_id = ? AND COALESCE(lease_holder_type,'') IN ('', ?)))"

type taskListMockSpec struct {
	id, title          string
	projectUID, teamID string
	creatorType        string
	creatorID          string
	assigneeType       string
	assigneeID         string
	leaseHolderType    string
	leaseHolderID      string
	submittedByType    string
	submittedByID      string
	status             string
	acceptanceRef      string
}

var taskListMockColumns = []string{
	"id", "project_uid", "parent_task_id", "executing_team_id", "title", "description", "status", "priority",
	"assignee_type", "assignee_id", "creator_type", "creator_id", "blocked_reason", "submission_id", "attempt", "version",
	"decision_class", "submitted_by_type", "submitted_by_id", "submitted_at", "result_status", "result_json",
	"result_digest", "cancel_reason", "replacement_task_id", "cancelled_at", "decision_status", "created_at",
	"updated_at", "lease_id", "lease_holder_type", "lease_holder_id", "lease_until",
	"checklist_json", "checklist_done", "checklist_total",
	"task_kind", "team_id", "main_task_id", "scope_type", "scope_id",
	"reviewers_json", "max_review_rounds", "review_status", "review_round",
	"workflow_instance_id", "workflow_node_key",
	"metadata_json", "retry_of_task_id", "source_event_id", "final_recipient_type", "final_recipient_id", "dispatch_agent_id", "acceptance_ref", "persist_json",
}

// taskListMockRows renders tasks rows with the same columns as taskRow
// (restore_planner_test.go), allowing the D11 tests to set the identity
// fields the list projection reads.
func taskListMockRows(specs ...taskListMockSpec) *sqlmock.Rows {
	rows := sqlmock.NewRows(taskListMockColumns)
	for _, s := range specs {
		if s.status == "" {
			s.status = "planned"
		}
		if s.projectUID == "" {
			s.projectUID = "p1"
		}
		if s.teamID == "" {
			s.teamID = "team-1"
		}
		rows.AddRow(
			s.id, s.projectUID, nil, nil, s.title, "desc", s.status, 2,
			s.assigneeType, s.assigneeID, s.creatorType, s.creatorID, nil, nil, 1, 1,
			"", s.submittedByType, s.submittedByID, nil, "", []byte("null"), "", nil, nil, nil, "", metaNow, metaNow,
			nil, s.leaseHolderType, s.leaseHolderID, nil, nil, 0, 0,
			"main", s.teamID, "", "team", s.teamID,
			[]byte("[]"), 3, "none", 0,
			"", "",
			[]byte("null"), "", "", "", "", "", s.acceptanceRef, nil,
		)
	}
	return rows
}

func taskListBody(t *testing.T, body []byte) map[string]string {
	t.Helper()
	var out struct {
		Tasks []taskView `json:"tasks"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode task list: %v (%s)", err, body)
	}
	byID := make(map[string]string, len(out.Tasks))
	for _, v := range out.Tasks {
		byID[v.ID] = v.Title
	}
	return byID
}

func taskListRequest(query, actorType, actorID, teamID string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/tasks"+query, nil)
	req.Header.Set("X-Atf-Actor-Type", actorType)
	req.Header.Set("X-Atf-Actor", actorID)
	if teamID != "" {
		req.Header.Set("X-Atf-Team", teamID)
	}
	return req
}

// TestTaskListWorkerProjectFilterNarrowsToSelfRelated pins D11 on the
// project-filter path: a Worker with a project read grant still receives only
// self-related rows (assignee here), never another principal's task title.
func TestTaskListWorkerProjectFilterNarrowsToSelfRelated(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	expectProjectRow(mock, "p1")
	expectACLLoad(mock, "p1", "team", nil, [][3]string{{"team-1", "rw"}})
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE 1=1 AND project_uid = ?"+taskListSelfRelationSQL+" ORDER BY updated_at DESC, id DESC LIMIT ?")).
		WithArgs("p1", "w1", "worker", "w1", "worker", "w1", "worker", 50).
		WillReturnRows(taskListMockRows(
			taskListMockSpec{id: "t-self", title: "self-visible", assigneeType: "worker", assigneeID: "w1"},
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
		t.Fatalf("worker list leaked another principal's task: %v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestTaskListRoleMatrixKeepsLeaderAdminHumanFull pins the non-Worker side of
// D11: Leader, Admin/system and Human L2 (project ACL, not assignee) still
// receive every task the project ACL allows.
func TestTaskListRoleMatrixKeepsLeaderAdminHumanFull(t *testing.T) {
	cases := []struct {
		name      string
		actorType string
		actorID   string
		teamID    string
		members   [][2]string
		teams     [][3]string
		admin     bool
		worker    bool
	}{
		{name: "worker", actorType: "worker", actorID: "w1", teamID: "team-1", teams: [][3]string{{"team-1", "rw"}}, worker: true},
		{name: "leader", actorType: "leader", actorID: "l1", teamID: "team-1", teams: [][3]string{{"team-1", "rw"}}},
		{name: "human L2 direct", actorType: "human", actorID: "h1", teamID: "team-1", members: [][2]string{{"h1", "contributor"}}},
		{name: "manager", actorType: "manager", actorID: "m1", teamID: "team-1", members: [][2]string{{"m1", "contributor"}}},
		{name: "admin/system", actorType: "system", actorID: "svc", admin: true},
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

			expectProjectRow(mock, "p1")
			expectACLLoad(mock, "p1", "team", tc.members, tc.teams)
			rows := taskListMockRows(
				taskListMockSpec{id: "t-self", title: "self-visible", assigneeType: "worker", assigneeID: "w1"},
				taskListMockSpec{id: "t-other", title: "SECRET-OTHER", creatorType: "human", creatorID: "h-other", assigneeType: "human", assigneeID: "h-other"},
			)
			if tc.worker {
				mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE 1=1 AND project_uid = ?"+taskListSelfRelationSQL+" ORDER BY updated_at DESC, id DESC LIMIT ?")).
					WithArgs("p1", tc.actorID, tc.actorType, tc.actorID, tc.actorType, tc.actorID, tc.actorType, 50).
					WillReturnRows(rows)
			} else {
				mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE 1=1 AND project_uid = ? ORDER BY updated_at DESC, id DESC LIMIT ?")).
					WithArgs("p1", 50).
					WillReturnRows(rows)
			}

			w := httptest.NewRecorder()
			mux.ServeHTTP(w, taskListRequest("?project_uid=p1", tc.actorType, tc.actorID, tc.teamID))
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			got := taskListBody(t, w.Body.Bytes())
			if _, ok := got["t-self"]; !ok {
				t.Fatalf("self task missing: %v", got)
			}
			if tc.worker {
				if _, ok := got["t-other"]; ok {
					t.Fatalf("worker list leaked another principal's task: %v", got)
				}
			} else {
				if _, ok := got["t-other"]; !ok {
					t.Fatalf("non-worker list was narrowed: %v", got)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestTaskListWorkerTeamFilterNarrowsToSelfRelated pins the team-filter path:
// self-related rows are kept and unrelated rows are dropped. The D11 read
// exception means the self-related row needs no project ACL load here.
func TestTaskListWorkerTeamFilterNarrowsToSelfRelated(t *testing.T) {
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
			taskListMockSpec{id: "t-self", title: "self-visible", leaseHolderType: "worker", leaseHolderID: "w1"},
			taskListMockSpec{id: "t-other", title: "SECRET-OTHER", creatorType: "human", creatorID: "h-other", assigneeType: "human", assigneeID: "h-other"},
		))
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
		t.Fatalf("worker team list leaked another principal's task: %v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestTaskListWorkerNarrowingWithoutACLEvaluator keeps D11 a role rule, not an
// ACL side effect: even the module/test handler configured without an ACL
// evaluator must not expose other principals' task titles to a Worker.
func TestTaskListWorkerNarrowingWithoutACLEvaluator(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	expectProjectRow(mock, "p1")
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE 1=1 AND project_uid = ?"+taskListSelfRelationSQL+" ORDER BY updated_at DESC, id DESC LIMIT ?")).
		WithArgs("p1", "w1", "worker", "w1", "worker", "w1", "worker", 50).
		WillReturnRows(taskListMockRows(
			taskListMockSpec{id: "t-self", title: "self-visible", creatorType: "worker", creatorID: "w1"},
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
		t.Fatalf("worker list without ACL evaluator leaked another task: %v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestTaskListHumanProjectFilterNonMemberHides pins the non-Worker side of the
// project ACL gate: a Human with no grant for the project still gets the
// hidden 404 and no task rows at all.
func TestTaskListHumanProjectFilterNonMemberHides(t *testing.T) {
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

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, taskListRequest("?project_uid=p1", "human", "h-outsider", "team-other"))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTaskRelatedToActor(t *testing.T) {
	cases := []struct {
		name      string
		task      *Task
		actorType string
		actorID   string
		want      bool
	}{
		{name: "creator", task: &Task{CreatorType: "worker", CreatorID: "w1"}, actorType: "worker", actorID: "w1", want: true},
		{name: "assignee", task: &Task{AssigneeType: "worker", AssigneeID: "w1"}, actorType: "worker", actorID: "w1", want: true},
		{name: "lease holder", task: &Task{LeaseHolderType: "worker", LeaseHolderID: "w1"}, actorType: "worker", actorID: "w1", want: true},
		{name: "legacy empty type", task: &Task{AssigneeID: "w1"}, actorType: "worker", actorID: "w1", want: true},
		{name: "other actor", task: &Task{AssigneeType: "worker", AssigneeID: "w2"}, actorType: "worker", actorID: "w1", want: false},
		{name: "human id collision", task: &Task{CreatorType: "human", CreatorID: "w1", AssigneeType: "human", AssigneeID: "w1"}, actorType: "worker", actorID: "w1", want: false},
		{name: "empty actor", task: &Task{AssigneeID: "w1"}, actorType: "worker", actorID: "", want: false},
		{name: "nil task", task: nil, actorType: "worker", actorID: "w1", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := taskRelatedToActor(tc.task, tc.actorType, tc.actorID); got != tc.want {
				t.Fatalf("taskRelatedToActor = %v, want %v", got, tc.want)
			}
		})
	}
}
