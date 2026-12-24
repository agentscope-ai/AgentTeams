package task

import (
	"context"
	"database/sql/driver"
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

const (
	scopeULIDGlobal = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	scopeULIDTeamA  = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	scopeULIDTeamB  = "01ARZ3NDEKTSV4RRFFQ69G5FAX"
)

// teamScopePredicate is the SQL predicate a caller in exactly one team
// generates for the (owner_scope, owner_team_key) filter.
const teamScopePredicate = "( (owner_scope = 'global' AND owner_team_key = '') OR (owner_scope IN ('team', 'cross_team') AND owner_team_key IN (?)) )"

func expectProjectUIDLookup(mock sqlmock.Sqlmock, ref string, uids ...string) {
	rows := sqlmock.NewRows([]string{"project_uid"})
	for _, uid := range uids {
		rows.AddRow(uid)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE project_uid = ?")).
		WithArgs(ref).WillReturnRows(rows)
}

func expectProjectKeyUIDs(mock sqlmock.Sqlmock, ref string, scope ProjectRefScope, uids ...string) {
	rows := sqlmock.NewRows([]string{"project_uid"})
	for _, uid := range uids {
		rows.AddRow(uid)
	}
	switch {
	case scope.Exact != nil:
		mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE project_key = ? AND owner_scope = ? AND owner_team_key = ? LIMIT 2")).
			WithArgs(ref, scope.Exact.OwnerScope, scope.Exact.TeamUID).WillReturnRows(rows)
	case scope.Unrestricted:
		mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE project_key = ? LIMIT 2")).
			WithArgs(ref).WillReturnRows(rows)
	case len(scope.CallerTeams) == 0:
		mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE project_key = ? AND owner_scope = 'global' AND owner_team_key = '' LIMIT 2")).
			WithArgs(ref).WillReturnRows(rows)
	default:
		args := []driver.Value{ref}
		for _, team := range scope.CallerTeams {
			args = append(args, team)
		}
		mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE project_key = ? AND " + teamScopePredicate + " LIMIT 2")).
			WithArgs(args...).WillReturnRows(rows)
	}
}

func expectProjectAliasUIDs(mock sqlmock.Sqlmock, ref string, scope ProjectRefScope, uids ...string) {
	rows := sqlmock.NewRows([]string{"project_uid"})
	for _, uid := range uids {
		rows.AddRow(uid)
	}
	switch {
	case scope.Exact != nil:
		mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_aliases WHERE alias_key = ? AND owner_scope = ? AND owner_team_key = ? LIMIT 2")).
			WithArgs(ref, scope.Exact.OwnerScope, scope.Exact.TeamUID).WillReturnRows(rows)
	case scope.Unrestricted:
		mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_aliases WHERE alias_key = ? LIMIT 2")).
			WithArgs(ref).WillReturnRows(rows)
	case len(scope.CallerTeams) == 0:
		mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_aliases WHERE alias_key = ? AND owner_scope = 'global' AND owner_team_key = '' LIMIT 2")).
			WithArgs(ref).WillReturnRows(rows)
	default:
		args := []driver.Value{ref}
		for _, team := range scope.CallerTeams {
			args = append(args, team)
		}
		mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_aliases WHERE alias_key = ? AND " + teamScopePredicate + " LIMIT 2")).
			WithArgs(args...).WillReturnRows(rows)
	}
}

func expectProjectScopeOf(mock sqlmock.Sqlmock, uid, ownerScope, ownerTeam string) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT owner_scope, COALESCE(owner_team_id, '') FROM projects WHERE project_uid = ?")).
		WithArgs(uid).
		WillReturnRows(sqlmock.NewRows([]string{"owner_scope", "owner_team_id"}).AddRow(ownerScope, ownerTeam))
}

func newScopeTestStore(t *testing.T) (*Store, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewStore(db), mock
}

// TestResolveProjectKeyIsScopeAware pins D12: project_key is unique only per
// (owner_scope, owner_team_key). The same key in the global namespace and a
// team namespace is ambiguous for every caller that can address both; only an
// explicit target scope or the canonical uid may disambiguate it.
func TestResolveProjectKeyIsScopeAware(t *testing.T) {
	const key = "mgr-req-20261213-235225"
	teamScope := ProjectRefScope{CallerTeams: []string{"team-a"}}

	t.Run("team caller global+team same key is ambiguous", func(t *testing.T) {
		s, mock := newScopeTestStore(t)
		expectProjectUIDLookup(mock, key)
		expectProjectKeyUIDs(mock, key, teamScope, scopeULIDGlobal, scopeULIDTeamA)
		_, err := s.ResolveProjectUID(context.Background(), key, teamScope)
		if !errors.Is(err, ErrProjectAmbiguous) {
			t.Fatalf("err = %v, want ErrProjectAmbiguous", err)
		}
		if strings.Contains(err.Error(), scopeULIDGlobal) || strings.Contains(err.Error(), scopeULIDTeamA) {
			t.Fatalf("ambiguous error leaked candidate uids: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("unrestricted caller global+team same key is ambiguous", func(t *testing.T) {
		s, mock := newScopeTestStore(t)
		unrestricted := ProjectRefScope{Unrestricted: true}
		expectProjectUIDLookup(mock, key)
		expectProjectKeyUIDs(mock, key, unrestricted, scopeULIDGlobal, scopeULIDTeamA)
		_, err := s.ResolveProjectUID(context.Background(), key, unrestricted)
		if !errors.Is(err, ErrProjectAmbiguous) {
			t.Fatalf("err = %v, want ErrProjectAmbiguous", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("explicit target scope resolves the team row", func(t *testing.T) {
		s, mock := newScopeTestStore(t)
		exact := ProjectRefScope{Exact: &ProjectScope{OwnerScope: "team", TeamUID: "team-a"}}
		expectProjectUIDLookup(mock, key)
		expectProjectKeyUIDs(mock, key, exact, scopeULIDTeamA)
		uid, err := s.ResolveProjectUID(context.Background(), key, exact)
		if err != nil || uid != scopeULIDTeamA {
			t.Fatalf("resolve = (%q, %v), want (%q, nil)", uid, err, scopeULIDTeamA)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("explicit global target scope resolves the global row", func(t *testing.T) {
		s, mock := newScopeTestStore(t)
		exact := ProjectRefScope{Exact: &ProjectScope{OwnerScope: "global"}}
		expectProjectUIDLookup(mock, key)
		expectProjectKeyUIDs(mock, key, exact, scopeULIDGlobal)
		uid, err := s.ResolveProjectUID(context.Background(), key, exact)
		if err != nil || uid != scopeULIDGlobal {
			t.Fatalf("resolve = (%q, %v), want (%q, nil)", uid, err, scopeULIDGlobal)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("global key is visible to a team caller", func(t *testing.T) {
		s, mock := newScopeTestStore(t)
		expectProjectUIDLookup(mock, "global-only")
		expectProjectKeyUIDs(mock, "global-only", teamScope, scopeULIDGlobal)
		uid, err := s.ResolveProjectUID(context.Background(), "global-only", teamScope)
		if err != nil || uid != scopeULIDGlobal {
			t.Fatalf("resolve = (%q, %v), want (%q, nil)", uid, err, scopeULIDGlobal)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}

// TestResolveProjectKeyCrossScopeIsolation pins that a team caller cannot
// resolve another team's key: the scoped query matches nothing and the lookup
// is a plain not-found (no cross-scope first-row fallback).
func TestResolveProjectKeyCrossScopeIsolation(t *testing.T) {
	const key = "team-b-only"
	teamA := ProjectRefScope{CallerTeams: []string{"team-a"}}

	t.Run("team A cannot resolve team B key", func(t *testing.T) {
		s, mock := newScopeTestStore(t)
		expectProjectUIDLookup(mock, key)
		expectProjectKeyUIDs(mock, key, teamA)
		expectProjectAliasUIDs(mock, key, teamA)
		_, err := s.ResolveProjectUID(context.Background(), key, teamA)
		if !errors.Is(err, ErrProjectNotFound) {
			t.Fatalf("err = %v, want ErrProjectNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("team B resolves its own key", func(t *testing.T) {
		s, mock := newScopeTestStore(t)
		teamB := ProjectRefScope{CallerTeams: []string{"team-b"}}
		expectProjectUIDLookup(mock, key)
		expectProjectKeyUIDs(mock, key, teamB, scopeULIDTeamB)
		uid, err := s.ResolveProjectUID(context.Background(), key, teamB)
		if err != nil || uid != scopeULIDTeamB {
			t.Fatalf("resolve = (%q, %v), want (%q, nil)", uid, err, scopeULIDTeamB)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("GetProjectByRef does not resolve another team key", func(t *testing.T) {
		s, mock := newScopeTestStore(t)
		mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryUID)).
			WithArgs(key).WillReturnRows(sqlmock.NewRows(projectRowCols))
		keyRows := sqlmock.NewRows(projectRowCols)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT "+projectColumnsRoom+" FROM projects WHERE project_key = ? AND "+teamScopePredicate+" LIMIT 2")).
			WithArgs(key, "team-a").WillReturnRows(keyRows)
		expectProjectAliasUIDs(mock, key, teamA)
		_, err := s.GetProjectByRef(context.Background(), key, teamA)
		if !errors.Is(err, ErrProjectNotFound) {
			t.Fatalf("err = %v, want ErrProjectNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}

func projectRowValues(t *testing.T, uid, key, ownerScope, ownerTeam string) []driver.Value {
	t.Helper()
	now := time.Now()
	return []driver.Value{uid, key, ownerScope, ownerTeam, "name-" + key, "active", "team", "", []byte{}, int64(1), now, now, []byte("{}"), ""}
}

// TestGetProjectByRefKeyScopeAmbiguity pins D12 on the read path: the scoped
// key select returns at most two candidates; two matches are a typed 409.
func TestGetProjectByRefKeyScopeAmbiguity(t *testing.T) {
	const key = "mgr-req-20261213-235225"
	teamScope := ProjectRefScope{CallerTeams: []string{"team-a"}}
	s, mock := newScopeTestStore(t)
	mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryUID)).
		WithArgs(key).WillReturnRows(sqlmock.NewRows(projectRowCols))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT "+projectColumnsRoom+" FROM projects WHERE project_key = ? AND "+teamScopePredicate+" LIMIT 2")).
		WithArgs(key, "team-a").
		WillReturnRows(sqlmock.NewRows(projectRowCols).
			AddRow(projectRowValues(t, scopeULIDGlobal, key, "global", "")...).
			AddRow(projectRowValues(t, scopeULIDTeamA, key, "team", "team-a")...))
	_, err := s.GetProjectByRef(context.Background(), key, teamScope)
	if !errors.Is(err, ErrProjectAmbiguous) {
		t.Fatalf("err = %v, want ErrProjectAmbiguous", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestResolveProjectAliasScope pins the alias namespace: aliases are stored per
// (owner_scope, owner_team_key); a row outside the caller scope is not found,
// an alias target outside the alias row's namespace fails closed, and two
// scoped aliases for the same key are ambiguous.
func TestResolveProjectAliasScope(t *testing.T) {
	const alias = "old-proj-key"
	teamA := ProjectRefScope{CallerTeams: []string{"team-a"}}

	t.Run("legacy alias in caller scope resolves after target validation", func(t *testing.T) {
		s, mock := newScopeTestStore(t)
		expectProjectUIDLookup(mock, alias)
		expectProjectKeyUIDs(mock, alias, teamA)
		expectProjectAliasUIDs(mock, alias, teamA, scopeULIDTeamA)
		expectProjectScopeOf(mock, scopeULIDTeamA, "team", "team-a")
		uid, err := s.ResolveProjectUID(context.Background(), alias, teamA)
		if err != nil || uid != scopeULIDTeamA {
			t.Fatalf("resolve = (%q, %v), want (%q, nil)", uid, err, scopeULIDTeamA)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("same alias in two scoped rows is ambiguous", func(t *testing.T) {
		s, mock := newScopeTestStore(t)
		expectProjectUIDLookup(mock, alias)
		expectProjectKeyUIDs(mock, alias, teamA)
		expectProjectAliasUIDs(mock, alias, teamA, scopeULIDGlobal, scopeULIDTeamA)
		_, err := s.ResolveProjectUID(context.Background(), alias, teamA)
		if !errors.Is(err, ErrProjectAmbiguous) {
			t.Fatalf("err = %v, want ErrProjectAmbiguous", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("alias pointing outside the caller scope fails closed", func(t *testing.T) {
		s, mock := newScopeTestStore(t)
		expectProjectUIDLookup(mock, alias)
		expectProjectKeyUIDs(mock, alias, teamA)
		// A stale/manual alias row sits in team-a's namespace but targets a
		// project owned by team-b: the target validation must reject it.
		expectProjectAliasUIDs(mock, alias, teamA, scopeULIDTeamB)
		expectProjectScopeOf(mock, scopeULIDTeamB, "team", "team-b")
		_, err := s.ResolveProjectUID(context.Background(), alias, teamA)
		if !errors.Is(err, ErrProjectNotFound) {
			t.Fatalf("err = %v, want ErrProjectNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("alias row in another scope is not found", func(t *testing.T) {
		s, mock := newScopeTestStore(t)
		expectProjectUIDLookup(mock, alias)
		expectProjectKeyUIDs(mock, alias, teamA)
		expectProjectAliasUIDs(mock, alias, teamA)
		_, err := s.ResolveProjectUID(context.Background(), alias, teamA)
		if !errors.Is(err, ErrProjectNotFound) {
			t.Fatalf("err = %v, want ErrProjectNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("GetProjectByRef rejects alias target outside caller scope", func(t *testing.T) {
		s, mock := newScopeTestStore(t)
		mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryUID)).
			WithArgs(alias).WillReturnRows(sqlmock.NewRows(projectRowCols))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT "+projectColumnsRoom+" FROM projects WHERE project_key = ? AND "+teamScopePredicate+" LIMIT 2")).
			WithArgs(alias, "team-a").WillReturnRows(sqlmock.NewRows(projectRowCols))
		expectProjectAliasUIDs(mock, alias, teamA, scopeULIDTeamB)
		mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryUID)).
			WithArgs(scopeULIDTeamB).
			WillReturnRows(sqlmock.NewRows(projectRowCols).
				AddRow(projectRowValues(t, scopeULIDTeamB, "team-b-key", "team", "team-b")...))
		_, err := s.GetProjectByRef(context.Background(), alias, teamA)
		if !errors.Is(err, ErrProjectNotFound) {
			t.Fatalf("err = %v, want ErrProjectNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}

// TestCreateProjectAliasProbeIsScoped pins that a legacy non-ULID uid is only
// accepted when its alias exists in the target owner scope.
func TestCreateProjectAliasProbeIsScoped(t *testing.T) {
	t.Setenv("AGENTTEAMS_ALLOW_LEGACY_PROJECT_UID", "")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_aliases WHERE alias_key = ? AND owner_scope = ? AND owner_team_key = ? LIMIT 2")).
		WithArgs("legacy-team-uid", "team", "team-a").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}))
	s := NewStore(db)
	p := &Project{UID: "legacy-team-uid", Key: "key-team", OwnerScope: "team", OwnerTeamID: "team-a", Name: "N"}
	_, err = s.CreateProject(context.Background(), p, Actor{Type: "system", ID: "svc"})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestCreateTaskKeyResolutionIsScoped pins D12 on the task-create entry point:
// a team caller cannot attach a task to another team's same-named key; a key
// with two addressable rows (global + caller team) is a typed 409; the next
// query is never reached.
func TestCreateTaskKeyResolutionIsScoped(t *testing.T) {
	t.Run("cross-scope key is not found", func(t *testing.T) {
		workDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { workDB.Close() })
		h := &Handler{Store: NewStore(workDB)}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")

		// exact-uid read misses
		mock.ExpectQuery(regexp.QuoteMeta("FROM projects WHERE project_uid = ?")).
			WithArgs("team-b-key").
			WillReturnRows(sqlmock.NewRows(projectRowCols13))
		// resolve: uid miss, scoped key miss, scoped alias miss
		expectProjectUIDLookup(mock, "team-b-key")
		teamA := ProjectRefScope{CallerTeams: []string{"team-a"}}
		expectProjectKeyUIDs(mock, "team-b-key", teamA)
		expectProjectAliasUIDs(mock, "team-b-key", teamA)

		req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", strings.NewReader(
			`{"id":"task-x","title":"t","project_uid":"team-b-key"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Atf-Actor-Type", "human")
		req.Header.Set("X-Atf-Actor", "alice")
		req.Header.Set("X-Atf-Team", "team-a")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("code = %d, want 404 (body %s)", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("ambiguous key is a typed 409", func(t *testing.T) {
		workDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { workDB.Close() })
		h := &Handler{Store: NewStore(workDB)}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")

		key := "mgr-req-20261213-235225"
		mock.ExpectQuery(regexp.QuoteMeta("FROM projects WHERE project_uid = ?")).
			WithArgs(key).
			WillReturnRows(sqlmock.NewRows(projectRowCols13))
		expectProjectUIDLookup(mock, key)
		// The scoped key select returns two rows (global + team copy).
		mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE project_key = ? AND "+teamScopePredicate+" LIMIT 2")).
			WithArgs(key, "team-a").
			WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow(scopeULIDGlobal).AddRow(scopeULIDTeamA))

		req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", strings.NewReader(
			`{"id":"task-x","title":"t","project_uid":"`+key+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Atf-Actor-Type", "human")
		req.Header.Set("X-Atf-Actor", "alice")
		req.Header.Set("X-Atf-Team", "team-a")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusConflict {
			t.Fatalf("code = %d, want 409 (body %s)", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"code":"ambiguous_project_ref"`) {
			t.Fatalf("body does not carry the typed ambiguous code: %s", w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("key unique in the caller scope joins the canonical project", func(t *testing.T) {
		workDB, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { workDB.Close() })
		h := &Handler{Store: NewStore(workDB)}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")

		key := "team-a-key"
		now := time.Now()
		mock.ExpectQuery(regexp.QuoteMeta("FROM projects WHERE project_uid = ?")).
			WithArgs(key).
			WillReturnRows(sqlmock.NewRows(projectRowCols13))
		expectProjectUIDLookup(mock, key)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE project_key = ? AND "+teamScopePredicate+" LIMIT 2")).
			WithArgs(key, "team-a").
			WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow(scopeULIDTeamA))
		mock.ExpectQuery(regexp.QuoteMeta("FROM projects WHERE project_uid = ?")).
			WithArgs(scopeULIDTeamA).
			WillReturnRows(sqlmock.NewRows(projectRowCols13).
				// A global project is addressable from the caller's team
				// scope; no team-scoped workstream link is created, keeping
				// this test focused on the scoped key resolution + view.
				AddRow(scopeULIDTeamA, key, "global", "", "name-a", "active", "human", "alice", []byte{}, int64(1), now, now, []byte("{}")))
		mock.ExpectBegin()
		mock.ExpectExec(regexp.QuoteMeta("INSERT INTO tasks")).
			WillReturnResult(sqlmock.NewResult(1, 1))
		createTaskTail(t, mock)

		req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", strings.NewReader(
			`{"id":"task-a","title":"t","project_uid":"`+key+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Atf-Actor-Type", "human")
		req.Header.Set("X-Atf-Actor", "alice")
		req.Header.Set("X-Atf-Team", "team-a")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusCreated {
			t.Fatalf("code = %d, want 201 (body %s)", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"project_uid":"`+scopeULIDTeamA+`"`) {
			t.Fatalf("task did not join the canonical project: %s", w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"project_key":"`+key+`"`) {
			t.Fatalf("created task view must carry project_key: %s", w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}

// projectRowCols13 is the GetProject (uid-only) scan shape used by the
// task-create path's exact-uid read (projectColumns, no origin room).
var projectRowCols13 = []string{
	"project_uid", "project_key", "owner_scope", "owner_team_id", "name", "status",
	"created_by_type", "created_by_id", "pause_sources_json", "version", "created_at", "updated_at", "metadata_json",
}

// TestACLRouteKeyAmbiguityIs409 pins the ACL surface: resolving a path key to
// the canonical project happens scoped, and an ambiguous key answers 409
// before any ACL load.
func TestACLRouteKeyAmbiguityIs409(t *testing.T) {
	workDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workDB.Close() })
	h := &Handler{Store: NewStore(workDB)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	key := "mgr-req-20261213-235225"
	expectProjectUIDLookup(mock, key)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects WHERE project_key = ? AND "+teamScopePredicate+" LIMIT 2")).
		WithArgs(key, "team-a").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow(scopeULIDGlobal).AddRow(scopeULIDTeamA))

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/"+key+"/acl", nil)
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "alice")
	req.Header.Set("X-Atf-Team", "team-a")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("code = %d, want 409 (body %s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"code":"ambiguous_project_ref"`) {
		t.Fatalf("body does not carry the typed ambiguous code: %s", w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestCallerProjectRefScope pins the caller→scope derivation: system/admin is
// unrestricted, team callers address global + their own teams, and a teamless
// non-admin caller is limited to the global namespace.
func TestCallerProjectRefScope(t *testing.T) {
	cases := []struct {
		name   string
		caller Caller
		want   ProjectRefScope
	}{
		{name: "system is unrestricted", caller: Caller{ActorType: "system"}, want: ProjectRefScope{Unrestricted: true}},
		{name: "manager is unrestricted", caller: Caller{ActorType: "manager"}, want: ProjectRefScope{Unrestricted: true}},
		{name: "team caller", caller: Caller{ActorType: "human", TeamUID: "team-a"}, want: ProjectRefScope{CallerTeams: []string{"team-a"}}},
		{name: "multi-team caller", caller: Caller{ActorType: "human", Teams: []string{"team-a", "team-b"}}, want: ProjectRefScope{CallerTeams: []string{"team-a", "team-b"}}},
		{name: "teamless non-admin", caller: Caller{ActorType: "human", ActorID: "alice"}, want: ProjectRefScope{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CallerProjectRefScope(tc.caller)
			if got.Unrestricted != tc.want.Unrestricted || strings.Join(got.CallerTeams, ",") != strings.Join(tc.want.CallerTeams, ",") {
				t.Fatalf("scope = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestGetTaskViewCarriesProjectKey pins D6: the service task detail carries
// the project_key next to the canonical project_uid so a view layer can tell
// the readable key apart from the global ULID.
func TestGetTaskViewCarriesProjectKey(t *testing.T) {
	workDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workDB.Close() })
	h := &Handler{Store: NewStore(workDB)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	now := time.Now()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).
		WithArgs("t1").
		WillReturnRows(taskListMockRows(taskListMockSpec{id: "t1", title: "t", projectUID: "p1"}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + projectColumns + " FROM projects WHERE project_uid = ?")).
		WithArgs("p1").
		WillReturnRows(sqlmock.NewRows(projectRowCols13).
			AddRow("p1", "proj-key-1", "team", "team-1", "P", "active", "human", "alice", []byte{}, int64(1), now, now, []byte("{}")))
	mock.ExpectQuery(regexp.QuoteMeta("FROM loops WHERE 1=1 AND project_uid = ? AND status = ?")).
		WithArgs("p1", "paused", 100).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/tasks/t1", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["project_uid"] != "p1" || body["project_key"] != "proj-key-1" {
		t.Fatalf("task view = %v, want project_uid=p1 and project_key=proj-key-1", body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestListTasksProjectFilterCarriesProjectKey pins D6 on the project-filtered
// list path (the workbench task-panel read): the resolved project row's key
// travels with every row, with no extra per-task query.
func TestListTasksProjectFilterCarriesProjectKey(t *testing.T) {
	workDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workDB.Close() })
	h := &Handler{Store: NewStore(workDB)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	now := time.Now()
	mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryUID)).
		WithArgs("p1").
		WillReturnRows(sqlmock.NewRows(projectRowCols).
			AddRow("p1", "proj-key-1", "team", "team-1", "P", "active", "human", "alice", []byte{}, int64(1), now, now, []byte("{}"), ""))
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE 1=1 AND project_uid = ? ORDER BY updated_at DESC, id DESC LIMIT ?")).
		WithArgs("p1", 50).
		WillReturnRows(taskListMockRows(taskListMockSpec{id: "t1", title: "t", projectUID: "p1"}))

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/tasks?project_uid=p1", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	var body struct {
		Tasks []map[string]any `json:"tasks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Tasks) != 1 || body.Tasks[0]["project_uid"] != "p1" || body.Tasks[0]["project_key"] != "proj-key-1" {
		t.Fatalf("tasks = %v, want project_uid=p1 and project_key=proj-key-1", body.Tasks)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
