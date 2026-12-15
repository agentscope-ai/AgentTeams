package task

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

var listProjectRowCols = []string{
	"project_uid", "project_key", "owner_scope", "owner_team_id", "name", "status",
	"created_by_type", "created_by_id", "pause_sources_json", "version", "created_at", "updated_at", "metadata_json",
}

func expectACLLoad(mock sqlmock.Sqlmock, uid, ownerScope string, members [][2]string, teams [][3]string) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(owner_scope,''), COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(owner_team_id,'') FROM projects WHERE project_uid = ?")).
		WithArgs(uid).
		WillReturnRows(sqlmock.NewRows([]string{"owner_scope", "owner_type", "owner_id", "owner_team_id"}).
			AddRow(ownerScope, "human", "", "team-1"))
	mrows := sqlmock.NewRows([]string{"principal_uid", "role"})
	for _, m := range members {
		mrows.AddRow(m[0], m[1])
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT principal_uid, role FROM project_members WHERE project_uid = ?")).
		WithArgs(uid).WillReturnRows(mrows)
	trows := sqlmock.NewRows([]string{"team_uid", "access_mode"})
	for _, tm := range teams {
		trows.AddRow(tm[0], tm[1])
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT team_uid, access_mode FROM project_teams WHERE project_uid = ?")).
		WithArgs(uid).WillReturnRows(trows)
}

// TestListProjectsUsesACLNotOwnerTeam pins the list endpoint: a direct
// project_members principal gets the project, and the query filters through
// the ACL rows rather than owner_team_id.
func TestListProjectsUsesACLNotOwnerTeam(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	mock.ExpectQuery(regexp.QuoteMeta("FROM projects WHERE (EXISTS (SELECT 1 FROM project_members m WHERE m.project_uid = projects.project_uid AND m.principal_uid = ?))")).
		WithArgs("alice", 100).
		WillReturnRows(sqlmock.NewRows(listProjectRowCols).
			AddRow("p-visible", "k", "team", "team-1", "P", "active", "human", "alice", []byte{}, int64(1), metaNow, metaNow, []byte("{}")))
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects", nil)
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "alice")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"project_uid":"p-visible"`) {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestListProjectsTeamGrantQuery(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	mock.ExpectQuery("FROM projects WHERE .*project_teams t").
		WithArgs("w", "team-a", 100).
		WillReturnRows(sqlmock.NewRows(listProjectRowCols))
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects", nil)
	req.Header.Set("X-Atf-Actor-Type", "worker")
	req.Header.Set("X-Atf-Actor", "w")
	req.Header.Set("X-Atf-Team", "team-a")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestListProjectsNoIdentityNoQuery: a principal-less caller sees nothing.
func TestListProjectsNoIdentityNoQuery(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"projects":[]`) {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestTaskListTeamFilterCannotBypassProjectACL pins the ?team_id fix: a team
// member receives only tasks whose project/task ACL allows the read.
func TestTaskListTeamFilterCannotBypassProjectACL(t *testing.T) {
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
		WillReturnRows(taskListMockRows(taskListMockSpec{
			id: "task-1", title: "live title", projectUID: "proj-1", assigneeType: "worker", assigneeID: "w1",
		}))
	expectACLLoad(mock, "proj-1", "team", nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/tasks?team_id=team-1", nil)
	req.Header.Set("X-Atf-Actor-Type", "worker")
	req.Header.Set("X-Atf-Actor", "w1")
	req.Header.Set("X-Atf-Team", "team-1")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"tasks":[]`) {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTaskListTeamFilterIncludesACLGrantedTask(t *testing.T) {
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
		WillReturnRows(taskListMockRows(taskListMockSpec{
			id: "task-1", title: "live title", projectUID: "proj-1", assigneeType: "worker", assigneeID: "w1",
		}))
	expectACLLoad(mock, "proj-1", "team", nil, [][3]string{{"team-1", "rw", ""}})
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/tasks?team_id=team-1", nil)
	req.Header.Set("X-Atf-Actor-Type", "worker")
	req.Header.Set("X-Atf-Actor", "w1")
	req.Header.Set("X-Atf-Team", "team-1")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"task-1"`) {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestCreateProjectRequiresHumanOwner pins the owner contract at the HTTP
// boundary: non-standalone owner-less creation and agent self-owner are
// rejected before any storage write.
func TestCreateProjectRequiresHumanOwner(t *testing.T) {
	cases := []struct {
		name  string
		actor string
		typ   string
		body  string
	}{
		{
			name: "non-human ownerless", actor: "mgr", typ: "manager",
			body: `{"project_key":"p1","name":"P1","owner_scope":"team","owner_team_id":"team-1","project_room_id":"!r:matrix"}`,
		},
		{
			name: "agent self-owner", actor: "mgr", typ: "manager",
			body: `{"project_key":"p1","name":"P1","owner_scope":"team","owner_team_id":"team-1","project_room_id":"!r:matrix","owner_human_uid":"mgr"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{Store: NewStore(nil), ACL: &ACLEvaluator{}}
			mux := http.NewServeMux()
			h.RegisterAt(mux, "/internal/v1")
			req := httptest.NewRequest(http.MethodPost, "/internal/v1/projects", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Atf-Actor-Type", tc.typ)
			req.Header.Set("X-Atf-Actor", tc.actor)
			req.Header.Set("X-Atf-Team", "team-1")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status=%d want 400 body=%s", w.Code, w.Body.String())
			}
		})
	}
}

// TestWorkflowSurfacesFollowProjectACL pins the workflow/checkpoint/approval
// entry points: a non-member is hidden with 404 before any workflow query.
func TestWorkflowSurfacesFollowProjectACL(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, body string
	}{
		{"workflow read", http.MethodGet, "/internal/v1/workflows/prj-x", ""},
		{"checkpoint list", http.MethodGet, "/internal/v1/workflows/prj-x/checkpoints", ""},
		{"checkpoint create", http.MethodPost, "/internal/v1/workflows/prj-x/checkpoints", `{"kind":"manual"}`},
		{"approval decide", http.MethodPost, "/internal/v1/workflows/prj-x/approvals", `{"node_key":"n1","decision":"approved"}`},
		{"workstream list", http.MethodGet, "/internal/v1/workflows/prj-x/workstreams", ""},
		{"project events", http.MethodGet, "/internal/v1/projects/prj-x/events", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
			mux := http.NewServeMux()
			h.RegisterAt(mux, "/internal/v1")
			if strings.Contains(tc.path, "/projects/") {
				expectProjectRow(mock, "prj-x")
			}
			expectACLLoad(mock, "prj-x", "team", nil, nil)
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Atf-Actor-Type", "human")
			req.Header.Set("X-Atf-Actor", "outsider")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusNotFound {
				t.Fatalf("status=%d want 404 body=%s", w.Code, w.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestGlobalEventsTeamScope pins 26-T4a:195: workers are denied, team-scoped
// callers get only events whose task is in their team and project ACL.
func TestGlobalEventsTeamScope(t *testing.T) {
	// worker -> 403, no feed query
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/events", nil)
	req.Header.Set("X-Atf-Actor-Type", "worker")
	req.Header.Set("X-Atf-Actor", "w1")
	req.Header.Set("X-Atf-Team", "team-1")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("worker events status=%d body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// team human -> feed row for a task whose project ACL denies -> filtered
	db, mock, err = sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h = &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux = http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	mock.ExpectQuery("FROM task_events WHERE 1=1 ORDER BY created_at DESC, seq DESC LIMIT ?").
		WithArgs(50).
		WillReturnRows(sqlmock.NewRows([]string{"event_id", "seq", "task_id", "project_uid", "kind", "from_status", "to_status", "actor_type", "actor_id", "action", "created_at"}).
			AddRow("ev1", int64(1), "task-1", "proj-1", "task.created", "", "planned", "human", "alice", "create", metaNow))
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id = ?").
		WithArgs("task-1").
		WillReturnRows(taskRow("planned", 1))
	expectACLLoad(mock, "proj-1", "team", nil, nil)
	req = httptest.NewRequest(http.MethodGet, "/internal/v1/events", nil)
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "h1")
	req.Header.Set("X-Atf-Team", "team-1")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"events":[]`) {
		t.Fatalf("filtered events status=%d body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestGlobalApprovalsFollowTaskACL: approval rows are visible only when the
// underlying task's project/task ACL allows the caller.
func TestGlobalApprovalsFollowTaskACL(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	mock.ExpectQuery(regexp.QuoteMeta("FROM approvals WHERE 1=1 ORDER BY created_at DESC LIMIT ?")).
		WithArgs(100).
		WillReturnRows(approvalRow("ap-1", "task-1", "restore", "pending", ""))
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id = ?").
		WithArgs("task-1").
		WillReturnRows(taskRow("planned", 1))
	expectACLLoad(mock, "proj-1", "team", nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/approvals", nil)
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "outsider")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"approvals":[]`) {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestGetApprovalNonMemberHides(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	mock.ExpectQuery(regexp.QuoteMeta("FROM approvals WHERE approval_id = ?")).
		WithArgs("ap-1").
		WillReturnRows(approvalRow("ap-1", "task-1", "restore", "pending", ""))
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id = ?").
		WithArgs("task-1").
		WillReturnRows(taskRow("planned", 1))
	expectACLLoad(mock, "proj-1", "team", nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/approvals/ap-1", nil)
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "outsider")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestACLHiddenResponseCarriesInternalMarker: ACL-hidden reads keep the
// public 404 body but add the internal X-Atf-ACL-Hidden header so the
// controller never treats them as "not imported" and falls back to legacy.
func TestACLHiddenResponseCarriesInternalMarker(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	expectProjectRow(mock, "prj-hidden")
	expectACLLoad(mock, "prj-hidden", "team", nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/prj-hidden", nil)
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "outsider")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Atf-ACL-Hidden") != "1" {
		t.Fatalf("missing X-Atf-ACL-Hidden marker: headers=%v", w.Header())
	}
	if !strings.Contains(w.Body.String(), `"code":"not_found"`) || strings.Contains(w.Body.String(), "acl hidden") {
		t.Fatalf("public hidden body leaked its reason: %s", w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestUnknownProject404HasNoACLHiddenMarker: a genuinely missing project
// stays a plain ErrNotFound so the controller may still fall back to an
// unimported legacy project.
func TestUnknownProject404HasNoACLHiddenMarker(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryUID)).WithArgs("zz-miss").
		WillReturnRows(sqlmock.NewRows(projectRowCols))
	mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryKey)).WithArgs("zz-miss").
		WillReturnRows(sqlmock.NewRows(projectRowCols))
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/zz-miss", nil)
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "outsider")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Atf-ACL-Hidden") != "" {
		t.Fatalf("unknown project must not carry ACL-hidden marker: %v", w.Header())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
