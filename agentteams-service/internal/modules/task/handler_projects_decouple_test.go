package task

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// #1808 A1 decouple: the project is an optional index. These tests pin the
// project-less create path (team and principal scopes), the preserved
// team-impersonation guard, the standalone=true compatibility path, and
// scope ACL/list visibility for project-less tasks.

// projectlessCreateSetup wires a work-pool handler with no res pool and no
// ACL (the default create path touches neither for a project-less task).
func projectlessCreateSetup(t *testing.T) (*http.ServeMux, sqlmock.Sqlmock) {
	t.Helper()
	workDB, workMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workDB.Close() })
	h := &Handler{Store: NewStore(workDB)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	return mux, workMock
}

func expectProjectlessCreateTail(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO tasks")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	createTaskTail(t, mock)
}

func decodeCreateView(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var view map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v (body %s)", err, w.Body.String())
	}
	return view
}

// TestCreateTaskProjectlessPrincipalScope: a team-less human creates a
// principal-scoped task without project_uid and without standalone.
func TestCreateTaskProjectlessPrincipalScope(t *testing.T) {
	mux, mock := projectlessCreateSetup(t)
	expectProjectlessCreateTail(t, mock)

	req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", strings.NewReader(
		`{"id":"task-p1","title":"principal task"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "h1")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 (body %s)", w.Code, w.Body.String())
	}
	view := decodeCreateView(t, w)
	if view["project_uid"] != "" && view["project_uid"] != nil {
		t.Fatalf("project_uid = %v, want empty", view["project_uid"])
	}
	if view["scope_type"] != "principal" || view["scope_id"] != "h1" {
		t.Fatalf("scope = (%v,%v), want (principal,h1)", view["scope_type"], view["scope_id"])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestCreateTaskProjectlessForeignTeamForbidden: the team-impersonation
// guard still applies on the default project-less path.
func TestCreateTaskProjectlessForeignTeamForbidden(t *testing.T) {
	mux, mock := projectlessCreateSetup(t)
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", strings.NewReader(
		`{"id":"task-x","title":"x","team_id":"team-other"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "leader")
	req.Header.Set("X-Atf-Actor", "l1")
	req.Header.Set("X-Atf-Team", "team-1")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("code = %d, want 403 (body %s)", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("no DB write expected: %v", err)
	}
}

// TestCreateTaskStandaloneCompatMaterialises: explicit standalone=true
// keeps the EnsureStandaloneProject materialisation (existing callers).
func TestCreateTaskStandaloneCompatMaterialises(t *testing.T) {
	mux, mock := projectlessCreateSetup(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE owner_scope = 'global' AND project_key = ?")).
		WithArgs("standalone-h1").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow("standalone-1"))
	// EnsureStandaloneProject GetProject + createTask GetProject.
	for i := 0; i < 2; i++ {
		mock.ExpectQuery(regexp.QuoteMeta("SELECT " + projectColumns + " FROM projects WHERE project_uid = ?")).
			WithArgs("standalone-1").
			WillReturnRows(sqlmock.NewRows([]string{
				"project_uid", "project_key", "owner_scope", "owner_team_id", "name", "status",
				"created_by_type", "created_by_id", "pause_sources_json", "version", "created_at", "updated_at", "metadata_json",
			}).AddRow("standalone-1", "standalone-h1", "global", "", "Standalone tasks", "active", "human", "h1", []byte{}, int64(1), time.Now(), time.Now(), []byte(`{"standalone":true}`)))
	}
	expectProjectlessCreateTail(t, mock)

	req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", strings.NewReader(
		`{"id":"task-s","title":"s","standalone":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "h1")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 (body %s)", w.Code, w.Body.String())
	}
	if view := decodeCreateView(t, w); view["project_uid"] != "standalone-1" {
		t.Fatalf("project_uid = %v, want standalone-1 (materialised)", view["project_uid"])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestAuthorizeTaskProjectlessScope pins scope ACL for project-less tasks:
// same-scope callers get write, strangers are hidden (404 semantics).
func TestAuthorizeTaskProjectlessScope(t *testing.T) {
	e := &ACLEvaluator{Store: NewStore(nil)}
	teamTask := &Task{ID: "t-team", ScopeType: ScopeTeam, TeamID: "team-1", ScopeID: "team-1", CreatorID: "h-creator"}
	principalTask := &Task{ID: "t-prin", ScopeType: ScopePrincipal, ScopeID: "h1", CreatorID: "h1", CreatorType: "human"}
	cases := []struct {
		name    string
		task    *Task
		caller  Caller
		write   bool
		wantErr error
	}{
		{"team member write", teamTask, Caller{ActorType: "leader", ActorID: "l1", TeamUID: "team-1"}, true, nil},
		{"team member read", teamTask, Caller{ActorType: "worker", ActorID: "w1", TeamUID: "team-1"}, false, nil},
		{"foreign team hidden", teamTask, Caller{ActorType: "human", ActorID: "h2", TeamUID: "team-2"}, false, ErrACLHidden},
		{"creator write", principalTask, Caller{ActorType: "human", ActorID: "h1"}, true, nil},
		{"stranger hidden", principalTask, Caller{ActorType: "human", ActorID: "h2"}, false, ErrACLHidden},
		{"admin write", principalTask, Caller{ActorType: "system", ActorID: "svc"}, true, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := e.AuthorizeTask(context.Background(), tc.task, tc.caller, tc.write)
			if tc.wantErr == nil && err != nil {
				t.Fatalf("AuthorizeTask err = %v, want nil", err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("AuthorizeTask err = %v, want %v", err, tc.wantErr)
			}
		})
	}
	// Write-role gate reports "scope" (not a project role) for project-less.
	role, err := e.authorizeTaskWriteRole(context.Background(), teamTask, Caller{ActorType: "leader", ActorID: "l1", TeamUID: "team-1"})
	if err != nil || role != "scope" {
		t.Fatalf("authorizeTaskWriteRole = (%q,%v), want (scope,nil)", role, err)
	}
	if _, err := e.authorizeTaskWriteRole(context.Background(), principalTask, Caller{ActorType: "human", ActorID: "h2"}); !errors.Is(err, ErrACLHidden) {
		t.Fatalf("stranger write err = %v, want ErrACLHidden", err)
	}
}

// projectlessListRow renders one project-less task row (project_uid NULL).
func projectlessListRow(id, title, scopeType, scopeID, creatorType, creatorID, teamID string) *sqlmock.Rows {
	return sqlmock.NewRows(taskListMockColumns).AddRow(
		id, nil, nil, nil, title, "desc", "planned", 2,
		nil, nil, creatorType, creatorID, nil, nil, 1, 1,
		"", "", "", nil, "", []byte("null"), "", nil, nil, nil, "", metaNow, metaNow,
		nil, nil, nil, nil, nil, 0, 0,
		"main", teamID, "", scopeType, scopeID,
		[]byte("[]"), 3, "none", 0,
		"", "",
		[]byte("null"), "", "", "", "", "", "", nil,
	)
}

// TestListProjectlessTeamScopeVisible: a team caller listing by its own
// team_id sees its project-less team task (per-task ACL filter).
func TestListProjectlessTeamScopeVisible(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE 1=1 AND team_id = ? ORDER BY updated_at DESC, id DESC LIMIT ?")).
		WithArgs("team-1", 50).
		WillReturnRows(projectlessListRow("t-team", "team task", "team", "team-1", "leader", "l1", "team-1"))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, taskListRequest("?team_id=team-1", "leader", "l1", "team-1"))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if got := taskListBody(t, w.Body.Bytes()); got["t-team"] != "team task" {
		t.Fatalf("list = %v, want t-team visible", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestListProjectlessPrincipalScopeVisible: a team-less human lists only
// its own principal-scope task; a stranger's principal task is filtered.
func TestListProjectlessPrincipalScopeVisible(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	rows := projectlessListRow("t-mine", "mine", "principal", "h1", "human", "h1", "")
	rows.AddRow("t-other", nil, nil, nil, "SECRET", "desc", "planned", 2,
		nil, nil, "human", "h2", nil, nil, 1, 1,
		"", "", "", nil, "", []byte("null"), "", nil, nil, nil, "", metaNow, metaNow,
		nil, nil, nil, nil, nil, 0, 0,
		"main", "", "", "principal", "h2",
		[]byte("[]"), 3, "none", 0,
		"", "",
		[]byte("null"), "", "", "", "", "", "", nil)
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE 1=1 ORDER BY updated_at DESC, id DESC LIMIT ?")).
		WithArgs(50).WillReturnRows(rows)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, taskListRequest("", "human", "h1", ""))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	got := taskListBody(t, w.Body.Bytes())
	if got["t-mine"] != "mine" {
		t.Fatalf("own principal task missing: %v", got)
	}
	if _, leaked := got["t-other"]; leaked {
		t.Fatalf("stranger principal task leaked: %v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
