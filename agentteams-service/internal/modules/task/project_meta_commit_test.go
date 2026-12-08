package task

// S4 tests for D7 (the service-side project meta CAS commit). Store level
// is sqlmock-based; handler level covers the ETag-based If-Match contract
// of PUT /projects/{uid}/meta.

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

// projectMetaETag builds the document ETag of a project row in the same
// shape the store scans it (lifecycleProjectRow values + optional residual
// metadata).
func projectMetaETag(status string, version int64, metadata map[string]any) string {
	p := Project{UID: "prj1", Key: "prj-key", OwnerScope: "team", OwnerTeamID: "team-a", Name: "Proj", Status: status, Version: version, CreatedAt: lifecycleNow, UpdatedAt: lifecycleNow, Metadata: metadata}
	return contentETag(p.MetaDocument())
}

func TestCommitProjectMetaMerge(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := &Store{DB: db}
	s.Now = func() time.Time { return lifecycleNow }
	body := map[string]any{
		"project_uid": "prj1", "name": "Proj", "status": "active",
		"owner_scope": "team", "custom_key": "v1",
	}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
		WillReturnRows(lifecycleProjectRow("active", "", 5))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE projects SET name = ?, status = ?, owner_scope = ?, metadata_json = ?, version = version + 1, updated_at = ? WHERE project_uid = ? AND version = ?")).
		WithArgs("Proj", "active", "team", "{\"custom_key\":\"v1\"}", lifecycleNow, "prj1", int64(5)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	p, etag, err := s.CommitProjectMeta(context.Background(), "prj1", body, projectMetaETag("active", 5, nil), Actor{Type: "user", ID: "u1"})
	if err != nil {
		t.Fatalf("CommitProjectMeta: %v", err)
	}
	if p.Version != 6 || p.Metadata["custom_key"] != "v1" {
		t.Fatalf("project = (v%d, %v), want (v6, custom_key=v1)", p.Version, p.Metadata)
	}
	if etag != projectMetaETag("active", 6, map[string]any{"custom_key": "v1"}) {
		t.Fatalf("etag = %q, want the ETag of the updated document", etag)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCommitProjectMetaMergePreservesExisting(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := &Store{DB: db}
	s.Now = func() time.Time { return lifecycleNow }
	// The row already carries a residual document: the commit MERGES, it
	// does not replace (the mission D7 semantics).
	rows := sqlmock.NewRows([]string{
		"project_uid", "project_key", "owner_scope", "owner_team_id", "name", "status",
		"created_by_type", "created_by_id", "pause_sources_json", "version", "created_at", "updated_at",
		"metadata_json",
	}).AddRow("prj1", "prj-key", "team", "team-a", "Proj", "active", "user", "owner-1", []byte{}, 5, lifecycleNow, lifecycleNow, []byte("{\"old\":\"keep\"}"))
	body := map[string]any{"project_uid": "prj1", "status": "active", "new": "v2"}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
		WillReturnRows(rows)
	mock.ExpectExec("UPDATE projects SET name = ?").
		WithArgs("Proj", "active", "team", "{\"new\":\"v2\",\"old\":\"keep\"}", lifecycleNow, "prj1", int64(5)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	p, _, err := s.CommitProjectMeta(context.Background(), "prj1", body, projectMetaETag("active", 5, map[string]any{"old": "keep"}), Actor{Type: "user", ID: "u1"})
	if err != nil {
		t.Fatalf("CommitProjectMeta: %v", err)
	}
	if p.Metadata["new"] != "v2" || p.Metadata["old"] != "keep" {
		t.Fatalf("merged metadata = %v, want new=v2 old=keep", p.Metadata)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCommitProjectMetaNoOp(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := &Store{DB: db}
	s.Now = func() time.Time { return lifecycleNow }
	body := map[string]any{"project_uid": "prj1", "status": "active"}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
		WillReturnRows(lifecycleProjectRow("active", "", 5))
	mock.ExpectCommit()
	p, etag, err := s.CommitProjectMeta(context.Background(), "prj1", body, projectMetaETag("active", 5, nil), Actor{Type: "user", ID: "u1"})
	if err != nil {
		t.Fatalf("CommitProjectMeta: %v", err)
	}
	if p.Version != 5 {
		t.Fatalf("version = %d, want 5 (no-op must not bump)", p.Version)
	}
	if etag != projectMetaETag("active", 5, nil) {
		t.Fatal("no-op must return the current document ETag")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCommitProjectMetaETagMismatch(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := &Store{DB: db}
	s.Now = func() time.Time { return lifecycleNow }
	body := map[string]any{"project_uid": "prj1", "status": "active", "custom_key": "v1"}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
		WillReturnRows(lifecycleProjectRow("active", "", 5))
	mock.ExpectRollback()
	_, _, err = s.CommitProjectMeta(context.Background(), "prj1", body, "deadbeef", Actor{Type: "user", ID: "u1"})
	if !errors.Is(err, ErrProjectMetaCommitConflict) {
		t.Fatalf("err = %v, want ErrProjectMetaCommitConflict", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCommitProjectMetaDomainValidation(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := &Store{DB: db}
	// All domain violations are rejected before any SQL runs.
	cases := []struct {
		name string
		body map[string]any
	}{
		{"status out of domain", map[string]any{"project_uid": "prj1", "status": "weird"}},
		{"name over 512", map[string]any{"project_uid": "prj1", "name": strings.Repeat("x", 513)}},
		{"owner_scope out of domain", map[string]any{"project_uid": "prj1", "owner_scope": "galaxy"}},
		{"project_uid mismatch", map[string]any{"project_uid": "prj-other", "status": "active"}},
	}
	for _, tc := range cases {
		_, _, err := s.CommitProjectMeta(context.Background(), "prj1", tc.body, projectMetaETag("active", 5, nil), Actor{Type: "user", ID: "u1"})
		if !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("%s: err = %v, want ErrInvalidRequest", tc.name, err)
		}
	}
}

func TestPutProjectMetaContract(t *testing.T) {
	t.Run("missing If-Match is 428", func(t *testing.T) {
		db, _, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		h := &Handler{Store: NewStore(db)}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		req := httptest.NewRequest(http.MethodPut, "/internal/v1/projects/prj1/meta", strings.NewReader("{\"project_uid\":\"prj1\",\"status\":\"active\"}"))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusPreconditionRequired {
			t.Fatalf("code = %d, want 428 (body %s)", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "precondition_required") {
			t.Fatalf("body missing precondition_required: %s", w.Body.String())
		}
	})
	t.Run("ETag mismatch is 409 conflict", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		h := &Handler{Store: NewStore(db)}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
			WillReturnRows(lifecycleProjectRow("active", "", 5))
		mock.ExpectRollback()
		req := httptest.NewRequest(http.MethodPut, "/internal/v1/projects/prj1/meta", strings.NewReader("{\"project_uid\":\"prj1\",\"status\":\"active\",\"custom_key\":\"v1\"}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", "deadbeef")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusConflict {
			t.Fatalf("code = %d, want 409 (body %s)", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "conflict") {
			t.Fatalf("body missing conflict code: %s", w.Body.String())
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
	t.Run("merge commit returns the document and the ETag header", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		s.Now = func() time.Time { return lifecycleNow }
		h := &Handler{Store: s}
		mux := http.NewServeMux()
		h.RegisterAt(mux, "/internal/v1")
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
			WillReturnRows(lifecycleProjectRow("active", "", 5))
		mock.ExpectExec("UPDATE projects SET name = ?").
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec("INSERT INTO .*audit_events").
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		req := httptest.NewRequest(http.MethodPut, "/internal/v1/projects/prj1/meta", strings.NewReader("{\"project_uid\":\"prj1\",\"status\":\"active\",\"custom_key\":\"v1\"}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("If-Match", projectMetaETag("active", 5, nil))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
		}
		if w.Header().Get("ETag") == "" {
			t.Fatal("missing ETag header")
		}
		var resp map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		doc, _ := resp["document"].(map[string]any)
		if doc == nil {
			t.Fatalf("response missing document: %v", resp)
		}
		if v, _ := doc["version"].(float64); v != 6 {
			t.Fatalf("document.version = %v, want 6", doc["version"])
		}
		if doc["custom_key"] != "v1" {
			t.Fatalf("document.custom_key = %v, want v1", doc["custom_key"])
		}
		etagStr, _ := resp["etag"].(string)
		if etagStr != projectMetaETag("active", 6, map[string]any{"custom_key": "v1"}) {
			t.Fatalf("etag = %q, want the ETag of the updated document", etagStr)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}
