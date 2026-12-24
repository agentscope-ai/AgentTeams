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

const testProjectULID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"

func TestIsProjectULID(t *testing.T) {
	for _, valid := range []string{testProjectULID, "01ARZ3NDEKTSV4RRFFQ69G5FA0", "0123456789ABCDEFGHJKMNPQRS"} {
		if !IsProjectULID(valid) {
			t.Fatalf("valid ULID rejected: %q", valid)
		}
	}
	for _, invalid := range []string{
		"", "p",
		"01ARZ3NDEKTSV4RRFFQ69G5FA",   // 25 chars
		"01ARZ3NDEKTSV4RRFFQ69G5FAVV", // 27 chars
		"proj-1797199502-a2a7a8",      // legacy prefixed id (22 chars)
		"e2e-r101-proj-0123456789",    // legacy 22-char id, never a valid new uid
		"01KBR185E2EKERNEL00000001",   // 26 chars but L is not Crockford
		"01arz3ndektsv4rrffq69g5fav",  // lowercase is not the canonical alphabet
		"01ARZ3NDEKTSV4RRFFQ69G5FAI",  // I/L/O/U are excluded
		"00000000000000000000000000",  // all-zero ULID is refused
	} {
		if IsProjectULID(invalid) {
			t.Fatalf("invalid ULID accepted: %q", invalid)
		}
	}
}

// expectCreateProjectTx mocks the CreateProject transaction for a standalone
// global project with no owner/team ACL seeds (the minimal write shape).
func expectCreateProjectTx(mock sqlmock.Sqlmock) {
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO projects").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO project_history_snapshots")).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
}

func newTestProject(uid, key string) *Project {
	return &Project{UID: uid, Key: key, OwnerScope: "global", Name: "N", Standalone: true}
}

func TestCreateProjectDefaultsOmittedUIDToULID(t *testing.T) {
	t.Setenv("AGENTTEAMS_ALLOW_LEGACY_PROJECT_UID", "")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expectCreateProjectTx(mock)
	s := NewStore(db)
	p, err := s.CreateProject(context.Background(), newTestProject("", "key-default"), Actor{Type: "system", ID: "svc"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !IsProjectULID(p.UID) {
		t.Fatalf("omitted uid was not minted as a 26-char ULID: %q (len %d)", p.UID, len(p.UID))
	}
	if p.Key != "key-default" {
		t.Fatalf("key = %q, want key-default", p.Key)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCreateProjectAcceptsExplicitULID(t *testing.T) {
	t.Setenv("AGENTTEAMS_ALLOW_LEGACY_PROJECT_UID", "")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expectCreateProjectTx(mock)
	s := NewStore(db)
	p, err := s.CreateProject(context.Background(), newTestProject(testProjectULID, "key-ulid"), Actor{Type: "system", ID: "svc"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if p.UID != testProjectULID {
		t.Fatalf("uid = %q, want the explicit ULID", p.UID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCreateProjectRejectsNonULIDUID(t *testing.T) {
	t.Setenv("AGENTTEAMS_ALLOW_LEGACY_PROJECT_UID", "")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The only query the rejected create may run is the alias probe.
	mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_aliases WHERE alias_key = ? AND owner_scope = ? AND owner_team_key = ? LIMIT 2")).
		WithArgs("proj-legacy-1", "global", "").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}))
	s := NewStore(db)
	_, err = s.CreateProject(context.Background(), newTestProject("proj-legacy-1", "key-legacy"), Actor{Type: "system", ID: "svc"})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	if !strings.Contains(err.Error(), "26-character Crockford ULID") {
		t.Fatalf("error does not explain the ULID contract: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCreateProjectLegacyGateAllowsNonULID(t *testing.T) {
	t.Setenv("AGENTTEAMS_ALLOW_LEGACY_PROJECT_UID", "true")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expectCreateProjectTx(mock)
	s := NewStore(db)
	p, err := s.CreateProject(context.Background(), newTestProject("proj-legacy-1", "key-legacy"), Actor{Type: "system", ID: "svc"})
	if err != nil {
		t.Fatalf("create with legacy gate: %v", err)
	}
	if p.UID != "proj-legacy-1" {
		t.Fatalf("uid = %q, want the legacy id under the gate", p.UID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCreateProjectLegacyGateStillRejectsOverlongUID(t *testing.T) {
	t.Setenv("AGENTTEAMS_ALLOW_LEGACY_PROJECT_UID", "true")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 41-char legacy controller id: rejected before any DB write (CHAR(26)).
	s := NewStore(db)
	_, err = s.CreateProject(context.Background(), newTestProject("proj-00000000-0000-0000-0000-000000000000", "key-41"), Actor{Type: "system", ID: "svc"})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCreateProjectAcceptsUIDKnownAsAlias(t *testing.T) {
	t.Setenv("AGENTTEAMS_ALLOW_LEGACY_PROJECT_UID", "")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_aliases WHERE alias_key = ? AND owner_scope = ? AND owner_team_key = ? LIMIT 2")).
		WithArgs("legacy-key-1", "global", "").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow(testProjectULID))
	expectCreateProjectTx(mock)
	s := NewStore(db)
	p, err := s.CreateProject(context.Background(), newTestProject("legacy-key-1", "key-alias"), Actor{Type: "system", ID: "svc"})
	if err != nil {
		t.Fatalf("create with alias-known uid: %v", err)
	}
	if p.UID != "legacy-key-1" {
		t.Fatalf("uid = %q, want the alias-known legacy uid", p.UID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestResolveProjectUIDAlias(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewStore(db)
	scope := ProjectRefScope{Unrestricted: true}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE project_uid = ?")).
		WithArgs("old-project-key").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE project_key = ? LIMIT 2")).
		WithArgs("old-project-key").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_aliases WHERE alias_key = ? LIMIT 2")).
		WithArgs("old-project-key").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow(testProjectULID))
	// The alias target's owner-scope namespace is validated (unrestricted
	// callers accept any namespace).
	mock.ExpectQuery(regexp.QuoteMeta("SELECT owner_scope, COALESCE(owner_team_id, '') FROM projects WHERE project_uid = ?")).
		WithArgs(testProjectULID).
		WillReturnRows(sqlmock.NewRows([]string{"owner_scope", "owner_team_id"}).AddRow("team", "team-1"))
	uid, err := s.ResolveProjectUID(context.Background(), "old-project-key", scope)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if uid != testProjectULID {
		t.Fatalf("uid = %q, want %q", uid, testProjectULID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestResolveProjectUIDExactUIDHasSingleLookup(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewStore(db)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE project_uid = ?")).
		WithArgs(testProjectULID).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow(testProjectULID))
	uid, err := s.ResolveProjectUID(context.Background(), testProjectULID, ProjectRefScope{})
	if err != nil || uid != testProjectULID {
		t.Fatalf("resolve = %q, %v; want %q, nil", uid, err, testProjectULID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestGetProjectByRefResolvesLegacyAlias pins the alias fallback on the main
// project read path: uid miss, key miss, alias hit, row by the alias target.
func TestGetProjectByRefResolvesLegacyAlias(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewStore(db)
	now := time.Now()
	mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryUID)).
		WithArgs("old-key").
		WillReturnRows(sqlmock.NewRows(projectRowCols))
	mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryKey)).
		WithArgs("old-key").
		WillReturnRows(sqlmock.NewRows(projectRowCols))
	mock.ExpectQuery(regexp.QuoteMeta(projectAliasQuery)).
		WithArgs("old-key").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow(testProjectULID))
	mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryUID)).
		WithArgs(testProjectULID).
		WillReturnRows(sqlmock.NewRows(projectRowCols).
			AddRow(testProjectULID, "new-key", "team", "team-1", "N", "active", "human", "alice", []byte{}, int64(1), now, now, []byte("{}"), ""))
	p, err := s.GetProjectByRef(context.Background(), "old-key", ProjectRefScope{Unrestricted: true})
	if err != nil {
		t.Fatalf("get by ref: %v", err)
	}
	if p.UID != testProjectULID || p.Key != "new-key" {
		t.Fatalf("resolved project = (%q, %q), want (%q, new-key)", p.UID, p.Key, testProjectULID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestCreateTaskResolvesProjectKey pins the task-create entry point: a task
// created with a legacy project key (TeamHarness projectId) joins the canonical
// project row instead of 404ing on the key.
func TestCreateTaskResolvesProjectKey(t *testing.T) {
	workDB, workMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workDB.Close() })
	s := NewStore(workDB)
	h := &Handler{Store: s}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	now := time.Now()
	// 1) exact-uid read by the legacy key misses
	workMock.ExpectQuery(regexp.QuoteMeta("FROM projects WHERE project_uid = ?")).
		WithArgs("p-key").
		WillReturnRows(sqlmock.NewRows([]string{
			"project_uid", "project_key", "owner_scope", "owner_team_id", "name", "status",
			"created_by_type", "created_by_id", "pause_sources_json", "version", "created_at", "updated_at", "metadata_json",
		}))
	// 2) ResolveProjectUID: uid miss, key hit
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE project_uid = ?")).
		WithArgs("p-key").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE project_key = ? LIMIT 2")).
		WithArgs("p-key").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow(testProjectULID))
	// 3) canonical row load
	workMock.ExpectQuery(regexp.QuoteMeta("FROM projects WHERE project_uid = ?")).
		WithArgs(testProjectULID).
		WillReturnRows(sqlmock.NewRows([]string{
			"project_uid", "project_key", "owner_scope", "owner_team_id", "name", "status",
			"created_by_type", "created_by_id", "pause_sources_json", "version", "created_at", "updated_at", "metadata_json",
		}).AddRow(testProjectULID, "p-key", "team", "", "name-p", "active", "team", "", []byte{}, int64(1), now, now, []byte("{}")))
	workMock.ExpectBegin()
	workMock.ExpectExec(regexp.QuoteMeta("INSERT INTO tasks")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	createTaskTail(t, workMock)

	req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", strings.NewReader(
		`{"id":"task-key","title":"t-key","project_uid":"p-key"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 (body %s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"project_uid":"`+testProjectULID+`"`) {
		t.Fatalf("task did not join the canonical project: %s", w.Body.String())
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
