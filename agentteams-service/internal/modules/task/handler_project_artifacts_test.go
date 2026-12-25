package task

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

const taskArtifactsQuery = "SELECT " + artifactColumns + " FROM task_artifacts WHERE task_id = ? ORDER BY created_at DESC, artifact_id DESC"

const projectArtifactsQuery = "SELECT " + artifactColumns + " FROM task_artifacts WHERE project_uid = ? OR (scope_kind = 'project' AND scope_id = ?) ORDER BY created_at DESC, artifact_id DESC LIMIT ? OFFSET ?"

var artifactMockCols = []string{
	"artifact_id", "name", "object_key", "provider", "bucket", "version_id", "etag", "snapshot_id",
	"size", "version", "sha256", "created_at", "task_id", "project_uid", "content_type", "source",
	"scope_kind", "scope_id", "kind", "state", "content_ref_json", "provenance_json", "declared_flag",
}

type artifactRowSpec struct {
	id, name           string
	taskID, projectUID string
	scopeKind          string
	scopeID            string
	kind, state        string
	source             string
	declared           bool
	contentRef         []byte
	provenance         []byte
}

// artifactMockRows builds the 0065 registry projection rows in artifactColumns
// order, filling the historical/backfilled defaults when a spec omits them.
func artifactMockRows(specs ...artifactRowSpec) *sqlmock.Rows {
	rows := sqlmock.NewRows(artifactMockCols)
	for i, s := range specs {
		scopeKind := s.scopeKind
		if scopeKind == "" {
			scopeKind = ArtifactScopeTask
		}
		scopeID := s.scopeID
		if scopeID == "" {
			scopeID = s.taskID
		}
		if scopeID == "" {
			scopeID = s.projectUID
		}
		kind := s.kind
		if kind == "" {
			kind = ArtifactKindFile
		}
		state := s.state
		if state == "" {
			state = ArtifactStateActive
		}
		source := s.source
		if source == "" {
			source = ArtifactSourceWorker
		}
		declared := int64(0)
		if s.declared {
			declared = 1
		}
		rows.AddRow(
			s.id, s.name, "objects/"+s.id, "", "", "", "", "",
			int64(42), int64(1), testArtifactSHA, metaNow.Add(-time.Duration(i)*time.Second),
			s.taskID, s.projectUID, "text/markdown", source,
			scopeKind, scopeID, kind, state, s.contentRef, s.provenance, declared,
		)
	}
	return rows
}

// TestGetTaskArtifacts_ReturnsRegistryFields pins the additive contract of
// GET /tasks/{id}/artifacts: the legacy PascalCase keys (ArtifactID / Name /
// ObjectKey / Sha256) keep their exact names for existing readers, and the
// 0065 registry fields plus content_ref_json/provenance_json are added.
func TestGetTaskArtifacts_ReturnsRegistryFields(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	const taskID = "task-1"
	const projectUID = "proj-1"
	contentRef := []byte(`{"kind":"object","provider":"minio","bucket":"b","object_key":"shared/tasks/task-1/reports/report.md","sha256":"` + testArtifactSHA + `","size":42}`)
	provenance := []byte(`{"message_event_id":"$evt","legacy_key":"shared/reports/abc/report.md"}`)
	mock.ExpectQuery(regexp.QuoteMeta(taskArtifactsQuery)).
		WithArgs(taskID).
		WillReturnRows(artifactMockRows(
			artifactRowSpec{
				id: "art-2", name: "report.md", taskID: taskID, projectUID: projectUID,
				scopeKind: ArtifactScopeTask, scopeID: taskID, kind: ArtifactKindReport,
				state: ArtifactStateHistorical, source: ArtifactSourceReport, declared: true,
				contentRef: contentRef, provenance: provenance,
			},
			artifactRowSpec{id: "art-1", name: "notes.txt", taskID: taskID, projectUID: projectUID},
		))

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/tasks/"+taskID+"/artifacts", nil)
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Artifacts []map[string]any `json:"artifacts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v; body=%s", err, w.Body.String())
	}
	if len(body.Artifacts) != 2 {
		t.Fatalf("artifacts=%d, want 2; body=%s", len(body.Artifacts), w.Body.String())
	}
	a := body.Artifacts[0]
	// Legacy JSON keys must stay byte-for-byte compatible.
	if a["ArtifactID"] != "art-2" || a["Name"] != "report.md" || a["ObjectKey"] != "objects/art-2" || a["Sha256"] != testArtifactSHA {
		t.Fatalf("legacy keys changed: %v", a)
	}
	// Registry extension.
	for key, want := range map[string]any{
		"task_id": taskID, "project_uid": projectUID, "content_type": "text/markdown",
		"source": ArtifactSourceReport, "scope_kind": ArtifactScopeTask, "scope_id": taskID,
		"kind": ArtifactKindReport, "state": ArtifactStateHistorical, "declared_flag": true,
	} {
		if a[key] != want {
			t.Fatalf("%s = %v, want %v (row %v)", key, a[key], want, a)
		}
	}
	ref, ok := a["content_ref_json"].(map[string]any)
	if !ok || ref["kind"] != "object" || ref["object_key"] != "shared/tasks/task-1/reports/report.md" {
		t.Fatalf("content_ref_json = %v, want decoded object", a["content_ref_json"])
	}
	prov, ok := a["provenance_json"].(map[string]any)
	if !ok || prov["message_event_id"] != "$evt" {
		t.Fatalf("provenance_json = %v, want decoded object", a["provenance_json"])
	}
	// Default row: 0065 defaults are visible and NULL JSON stays omitted.
	b := body.Artifacts[1]
	if b["scope_kind"] != ArtifactScopeTask || b["kind"] != ArtifactKindFile || b["state"] != ArtifactStateActive || b["declared_flag"] != false {
		t.Fatalf("default row fields = %v", b)
	}
	if _, present := b["content_ref_json"]; present {
		t.Fatalf("NULL content_ref_json must be omitted, got %v", b["content_ref_json"])
	}
	if _, present := b["provenance_json"]; present {
		t.Fatalf("NULL provenance_json must be omitted, got %v", b["provenance_json"])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestGetProjectArtifacts_AggregatesAndPaginates pins the new read-only
// project aggregate: task-scope rows (via project_uid) and project-scope
// rows (scope_kind='project', scope_id=project_uid) come back newest first,
// with limit/offset paging and next_offset at the page boundary.
func TestGetProjectArtifacts_AggregatesAndPaginates(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	const uid = "prj-pg"
	expectProjectRow(mock, uid)
	mock.ExpectQuery(regexp.QuoteMeta(projectArtifactsQuery)).
		WithArgs(uid, uid, 2, 0).
		WillReturnRows(artifactMockRows(
			artifactRowSpec{id: "art-task", name: "report.md", taskID: "task-1", projectUID: uid, kind: ArtifactKindReport, state: ArtifactStateHistorical, source: ArtifactSourceReport, declared: true},
			artifactRowSpec{id: "art-proj", name: "result.md", projectUID: uid, scopeKind: ArtifactScopeProject, scopeID: uid, kind: ArtifactKindResult, state: ArtifactStateHistorical, source: ArtifactSourceLegacy, declared: true},
		))

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/"+uid+"/artifacts?limit=2", nil)
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var page1 struct {
		ProjectID  string           `json:"project_id"`
		Artifacts  []map[string]any `json:"artifacts"`
		NextOffset *int             `json:"next_offset"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page1); err != nil {
		t.Fatalf("unmarshal page 1: %v; body=%s", err, w.Body.String())
	}
	if page1.ProjectID != uid {
		t.Fatalf("project_id=%q, want %q", page1.ProjectID, uid)
	}
	if len(page1.Artifacts) != 2 || page1.NextOffset == nil || *page1.NextOffset != 2 {
		t.Fatalf("page 1 = %s, want 2 artifacts + next_offset 2", w.Body.String())
	}
	taskRow, projectRow := page1.Artifacts[0], page1.Artifacts[1]
	if taskRow["task_id"] != "task-1" || taskRow["scope_kind"] != ArtifactScopeTask || taskRow["kind"] != ArtifactKindReport {
		t.Fatalf("task-scope row = %v", taskRow)
	}
	if projectRow["scope_kind"] != ArtifactScopeProject || projectRow["project_uid"] != uid || projectRow["kind"] != ArtifactKindResult {
		t.Fatalf("project-scope row = %v", projectRow)
	}
	if _, present := projectRow["task_id"]; present {
		t.Fatalf("project-scope row must omit task_id, got %v", projectRow["task_id"])
	}

	// Page 2 ends at the tail: no next_offset.
	expectProjectRow(mock, uid)
	mock.ExpectQuery(regexp.QuoteMeta(projectArtifactsQuery)).
		WithArgs(uid, uid, 2, 2).
		WillReturnRows(artifactMockRows(artifactRowSpec{id: "art-old", name: "old.txt", taskID: "task-0", projectUID: uid}))
	req2 := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/"+uid+"/artifacts?limit=2&offset=2", nil)
	req2.Header.Set("X-Atf-Actor-Type", "system")
	req2.Header.Set("X-Atf-Actor", "svc-x")
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("page 2 status=%d; body=%s", w2.Code, w2.Body.String())
	}
	var page2 struct {
		Artifacts  []map[string]any `json:"artifacts"`
		NextOffset *int             `json:"next_offset"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &page2); err != nil {
		t.Fatalf("unmarshal page 2: %v", err)
	}
	if len(page2.Artifacts) != 1 || page2.NextOffset != nil {
		t.Fatalf("page 2 = %s, want 1 artifact + no next_offset", w2.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestGetProjectArtifacts_RejectsBadPaging pins the paging validation: the
// project is resolved first (as on the rooms/events routes), then limit and
// offset must be well-formed before any artifact query is issued.
func TestGetProjectArtifacts_RejectsBadPaging(t *testing.T) {
	cases := []string{"?limit=0", "?limit=abc", "?offset=-1", "?offset=x"}
	for _, query := range cases {
		t.Run(query, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			h := &Handler{Store: NewStore(db)}
			mux := http.NewServeMux()
			h.RegisterAt(mux, "/internal/v1")
			const uid = "prj-bad"
			expectProjectRow(mock, uid)
			req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/"+uid+"/artifacts"+query, nil)
			req.Header.Set("X-Atf-Actor-Type", "system")
			req.Header.Set("X-Atf-Actor", "svc-x")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status=%d, want 400; body=%s", w.Code, w.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

// TestGetProjectArtifacts_ResolvesKeyWithinCallerScope pins the scope passed
// to GetProjectByRef: a key-addressed artifacts read must resolve the project
// key inside the caller's accessible team namespace (same scope as rooms and
// events), not in the unrestricted global namespace.
func TestGetProjectArtifacts_ResolvesKeyWithinCallerScope(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	const key = "svc-art-key"
	const uid = scopeULIDTeamA
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + projectColumnsRoom + " FROM projects WHERE project_uid = ?")).
		WithArgs(key).WillReturnRows(sqlmock.NewRows(projectRowCols))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT "+projectColumnsRoom+" FROM projects WHERE project_key = ? AND "+teamScopePredicate+" LIMIT 2")).
		WithArgs(key, "team-a").
		WillReturnRows(sqlmock.NewRows(projectRowCols).AddRow(projectRowValues(t, uid, key, "team", "team-a")...))
	mock.ExpectQuery(regexp.QuoteMeta(projectArtifactsQuery)).
		WithArgs(uid, uid, 2, 0).
		WillReturnRows(artifactMockRows(artifactRowSpec{id: "art-key", name: "report.md", taskID: "task-1", projectUID: uid}))

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/"+key+"/artifacts?limit=2", nil)
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "human-1")
	req.Header.Set("X-Atf-Team", "team-a")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var page struct {
		ProjectID string           `json:"project_id"`
		Artifacts []map[string]any `json:"artifacts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("unmarshal: %v; body=%s", err, w.Body.String())
	}
	if page.ProjectID != uid || len(page.Artifacts) != 1 || page.Artifacts[0]["ArtifactID"] != "art-key" {
		t.Fatalf("page = %s, want project %s + art-key", w.Body.String(), uid)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
