package task

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

const (
	templateHeaderQuery = "SELECT template_id, template_key, name, scope, current_version, COALESCE(owner_team_uid, ''), COALESCE(owner_project_uid, '') FROM workflow_templates WHERE template_id = ?"
	templateGetQuery    = "SELECT template_id, template_key, name, scope, current_version FROM workflow_templates WHERE template_id = ?"
)

func templateRequest(method, path, body, actorType, actorID, team string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", actorType)
	req.Header.Set("X-Atf-Actor", actorID)
	if team != "" {
		req.Header.Set("X-Atf-Team", team)
	}
	return req
}

func expectTemplateHeader(mock sqlmock.Sqlmock, id, scope, ownerTeam, ownerProject string, version int) {
	mock.ExpectQuery(regexp.QuoteMeta(templateHeaderQuery)).
		WithArgs(id).
		WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version", "owner_team_uid", "owner_project_uid"}).
			AddRow(id, "k", "T", scope, version, ownerTeam, ownerProject))
}

func expectTemplateHeaderMissing(mock sqlmock.Sqlmock, id string) {
	mock.ExpectQuery(regexp.QuoteMeta(templateHeaderQuery)).
		WithArgs(id).
		WillReturnError(sql.ErrNoRows)
}

func expectTemplateRead(mock sqlmock.Sqlmock, id, scope string, version int, definition string) {
	mock.ExpectQuery(regexp.QuoteMeta(templateGetQuery)).
		WithArgs(id).
		WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version"}).
			AddRow(id, "k", "T", scope, version))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(definition_json, '{}') FROM workflow_template_versions WHERE template_id = ? AND version = ?")).
		WithArgs(id, version).
		WillReturnRows(sqlmock.NewRows([]string{"definition_json"}).AddRow(definition))
}

func TestListWorkflowTemplatesProjectVisibility(t *testing.T) {
	t.Run("non-member does not see project templates", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectACLLoad(mock, "prj-1", "team", nil, nil)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT template_id, template_key, name, scope, current_version FROM workflow_templates WHERE (scope = 'global') ORDER BY updated_at DESC")).
			WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version"}).
				AddRow("tpl-global", "g", "Global", "global", 1))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, templateRequest(http.MethodGet, "/internal/v1/workflows/templates?project_uid=prj-1", "", "human", "outsider", ""))
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "tpl-project") || !strings.Contains(w.Body.String(), "tpl-global") {
			t.Fatalf("unexpected template list: %s", w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("scope filter cannot bypass project visibility", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectACLLoad(mock, "prj-1", "team", nil, nil)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT template_id, template_key, name, scope, current_version FROM workflow_templates WHERE (scope = 'global') AND scope = ? ORDER BY updated_at DESC")).
			WithArgs("project").
			WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version"}))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, templateRequest(http.MethodGet, "/internal/v1/workflows/templates?scope=project&project_uid=prj-1", "", "human", "outsider", ""))
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "tpl-project") {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("project member sees project templates", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectACLLoad(mock, "prj-1", "team", [][2]string{{"alice", "reader"}}, nil)
		mock.ExpectQuery(regexp.QuoteMeta("SELECT template_id, template_key, name, scope, current_version FROM workflow_templates WHERE (scope = 'global' OR (scope = 'project' AND owner_project_uid = ?)) ORDER BY updated_at DESC")).
			WithArgs("prj-1").
			WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version"}).
				AddRow("tpl-global", "g", "Global", "global", 1).
				AddRow("tpl-project", "p", "Project", "project", 1))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, templateRequest(http.MethodGet, "/internal/v1/workflows/templates?project_uid=prj-1", "", "human", "alice", ""))
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		body := w.Body.String()
		if !strings.Contains(body, "tpl-project") || !strings.Contains(body, "tpl-global") {
			t.Fatalf("unexpected template list: %s", body)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestListWorkflowTemplatesTeamVisibility(t *testing.T) {
	t.Run("team member sees own team templates", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		mock.ExpectQuery(regexp.QuoteMeta("SELECT template_id, template_key, name, scope, current_version FROM workflow_templates WHERE (scope = 'global' OR (scope = 'team' AND owner_team_uid IN (?))) ORDER BY updated_at DESC")).
			WithArgs("team-a").
			WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version"}).
				AddRow("tpl-team", "t", "Team", "team", 1))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, templateRequest(http.MethodGet, "/internal/v1/workflows/templates?team_uid=team-a", "", "human", "alice", "team-a"))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "tpl-team") {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("other team cannot see team templates", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		mock.ExpectQuery(regexp.QuoteMeta("SELECT template_id, template_key, name, scope, current_version FROM workflow_templates WHERE (scope = 'global') ORDER BY updated_at DESC")).
			WillReturnRows(sqlmock.NewRows([]string{"template_id", "template_key", "name", "scope", "current_version"}).
				AddRow("tpl-global", "g", "Global", "global", 1))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, templateRequest(http.MethodGet, "/internal/v1/workflows/templates?team_uid=team-b", "", "human", "alice", "team-a"))
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "tpl-team") {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestGetTemplateVersionACL(t *testing.T) {
	t.Run("project non-member hidden", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectTemplateHeader(mock, "tpl-project", "project", "", "prj-1", 1)
		expectACLLoad(mock, "prj-1", "team", nil, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, templateRequest(http.MethodGet, "/internal/v1/workflows/templates/tpl-project/versions/1", "", "human", "outsider", ""))
		if w.Code != http.StatusNotFound {
			t.Fatalf("status=%d want 404 body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("project member allowed", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectTemplateHeader(mock, "tpl-project", "project", "", "prj-1", 1)
		expectACLLoad(mock, "prj-1", "team", [][2]string{{"alice", "reader"}}, nil)
		expectTemplateRead(mock, "tpl-project", "project", 1, `{"nodes":[]}`)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, templateRequest(http.MethodGet, "/internal/v1/workflows/templates/tpl-project/versions/1", "", "human", "alice", ""))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"template_id":"tpl-project"`) {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("other team hidden", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectTemplateHeader(mock, "tpl-team", "team", "team-b", "", 1)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, templateRequest(http.MethodGet, "/internal/v1/workflows/templates/tpl-team/versions/1", "", "human", "alice", "team-a"))
		if w.Code != http.StatusNotFound {
			t.Fatalf("status=%d want 404 body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func expectTemplateCreateTx(mock sqlmock.Sqlmock, id, key, name, scope string, ownerTeam, ownerProject any, principal string) {
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT current_version FROM workflow_templates WHERE template_id = ?")).
		WithArgs(id).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("INSERT INTO workflow_templates").
		WithArgs(id, key, name, scope, ownerTeam, ownerProject, principal, sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO workflow_template_versions").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
}

func TestUpsertWorkflowTemplateACL(t *testing.T) {
	t.Run("project admin allowed", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectTemplateHeaderMissing(mock, "tpl-project")
		expectACLLoad(mock, "prj-1", "team", [][2]string{{"alice", "owner"}}, nil)
		expectTemplateCreateTx(mock, "tpl-project", "k", "P", "project", nil, "prj-1", "alice")
		expectTemplateRead(mock, "tpl-project", "project", 1, `{"nodes":[]}`)
		w := httptest.NewRecorder()
		body := `{"template_id":"tpl-project","key":"k","name":"P","scope":"project","project_uid":"prj-1","definition":{"nodes":[]}}`
		mux.ServeHTTP(w, templateRequest(http.MethodPost, "/internal/v1/workflows/templates", body, "human", "alice", ""))
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("project contributor denied", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectTemplateHeaderMissing(mock, "tpl-project")
		expectACLLoad(mock, "prj-1", "team", [][2]string{{"alice", "contributor"}}, nil)
		w := httptest.NewRecorder()
		body := `{"template_id":"tpl-project","key":"k","name":"P","scope":"project","project_uid":"prj-1"}`
		mux.ServeHTTP(w, templateRequest(http.MethodPost, "/internal/v1/workflows/templates", body, "human", "alice", ""))
		if w.Code != http.StatusForbidden {
			t.Fatalf("status=%d want 403 body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("project non-member hidden", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectTemplateHeaderMissing(mock, "tpl-project")
		expectACLLoad(mock, "prj-1", "team", nil, nil)
		w := httptest.NewRecorder()
		body := `{"template_id":"tpl-project","key":"k","name":"P","scope":"project","project_uid":"prj-1"}`
		mux.ServeHTTP(w, templateRequest(http.MethodPost, "/internal/v1/workflows/templates", body, "human", "outsider", ""))
		if w.Code != http.StatusNotFound {
			t.Fatalf("status=%d want 404 body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("global non-system denied", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, templateRequest(http.MethodPost, "/internal/v1/workflows/templates", `{"key":"k","name":"G"}`, "human", "alice", ""))
		if w.Code != http.StatusForbidden {
			t.Fatalf("status=%d want 403 body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("global system allowed", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectTemplateCreateTx(mock, "tpl-global", "k", "G", "global", nil, nil, "controller")
		expectTemplateRead(mock, "tpl-global", "global", 1, `{"nodes":[]}`)
		w := httptest.NewRecorder()
		body := `{"template_id":"tpl-global","key":"k","name":"G","scope":"global","definition":{"nodes":[]}}`
		mux.ServeHTTP(w, templateRequest(http.MethodPost, "/internal/v1/workflows/templates", body, "system", "controller", ""))
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("team leader allowed", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectTemplateHeaderMissing(mock, "tpl-team")
		expectTemplateCreateTx(mock, "tpl-team", "k", "T", "team", "team-a", nil, "lead")
		expectTemplateRead(mock, "tpl-team", "team", 1, `{"nodes":[]}`)
		w := httptest.NewRecorder()
		body := `{"template_id":"tpl-team","key":"k","name":"T","scope":"team","team_uid":"team-a","definition":{"nodes":[]}}`
		mux.ServeHTTP(w, templateRequest(http.MethodPost, "/internal/v1/workflows/templates", body, "leader", "lead", "team-a"))
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("team member denied", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectTemplateHeaderMissing(mock, "tpl-team")
		w := httptest.NewRecorder()
		body := `{"template_id":"tpl-team","key":"k","name":"T","scope":"team","team_uid":"team-a"}`
		mux.ServeHTTP(w, templateRequest(http.MethodPost, "/internal/v1/workflows/templates", body, "human", "alice", "team-a"))
		if w.Code != http.StatusForbidden {
			t.Fatalf("status=%d want 403 body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPublishWorkflowTemplateACL(t *testing.T) {
	t.Run("project contributor denied", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectTemplateHeader(mock, "tpl-project", "project", "", "prj-1", 1)
		expectACLLoad(mock, "prj-1", "team", [][2]string{{"alice", "contributor"}}, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, templateRequest(http.MethodPost, "/internal/v1/workflows/templates/tpl-project/publish", `{"version":1}`, "human", "alice", ""))
		if w.Code != http.StatusForbidden {
			t.Fatalf("status=%d want 403 body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("project admin allowed", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectTemplateHeader(mock, "tpl-project", "project", "", "prj-1", 1)
		expectACLLoad(mock, "prj-1", "team", [][2]string{{"alice", "admin"}}, nil)
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta("SELECT current_version FROM workflow_templates WHERE template_id = ?")).
			WithArgs("tpl-project").
			WillReturnRows(sqlmock.NewRows([]string{"current_version"}).AddRow(1))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT status, published_at FROM workflow_template_versions WHERE template_id = ? AND version = ?")).
			WithArgs("tpl-project", 1).
			WillReturnRows(sqlmock.NewRows([]string{"status", "published_at"}).AddRow("draft", nil))
		mock.ExpectExec("UPDATE workflow_template_versions SET status = 'published'").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("UPDATE workflow_templates SET status = 'published'").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		expectTemplateRead(mock, "tpl-project", "project", 1, `{"nodes":[]}`)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, templateRequest(http.MethodPost, "/internal/v1/workflows/templates/tpl-project/publish", `{"version":1}`, "human", "alice", ""))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"published"`) {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("global non-system denied", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		expectTemplateHeader(mock, "tpl-global", "global", "", "", 1)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, templateRequest(http.MethodPost, "/internal/v1/workflows/templates/tpl-global/publish", `{"version":1}`, "human", "alice", ""))
		if w.Code != http.StatusForbidden {
			t.Fatalf("status=%d want 403 body=%s", w.Code, w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}
