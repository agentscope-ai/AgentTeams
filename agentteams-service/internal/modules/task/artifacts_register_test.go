package task

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

const registerArtifactInsertSQL = "INSERT INTO task_artifacts (artifact_id, task_id, team_uid, project_uid, name, object_key, provider, bucket, version_id, etag, snapshot_id, size, version, sha256, content_type, source, registered_by_type, registered_by_id, created_at, scope_kind, scope_id, kind, state) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, 'worker', ?, ?, ?, 'task', ?, 'file', 'active')"

// TestRegisterArtifact_WritesRegistryScopeFields pins that the existing
// task-artifact writer keeps its request/response contract while inserting a
// consistent 0065 registry row: task scope, scope_id=task_id, file kind and
// active state. No new validation is wired into this writer in R3.
func TestRegisterArtifact_WritesRegistryScopeFields(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := metaStore(t, db)

	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).
		WithArgs("task-1").
		WillReturnRows(taskRow("in_progress", 5))
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(registerArtifactInsertSQL)).
		WithArgs(
			sqlmock.AnyArg(), "task-1", nil, "proj-1", "report.md", "shared/tasks/task-1/report.md",
			nil, nil, nil, nil, nil, int64(42), testArtifactSHA, "text/markdown",
			"system", "svc-x", metaNow, "task-1",
		).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec("INSERT INTO task_events").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	a, err := s.RegisterArtifact(context.Background(), "task-1", ArtifactInput{
		Name: "report.md", ObjectKey: "shared/tasks/task-1/report.md",
		Sha256: testArtifactSHA, Size: 42, ContentType: "text/markdown",
	}, Actor{Type: "system", ID: "svc-x"})
	if err != nil {
		t.Fatalf("RegisterArtifact: %v", err)
	}
	if a.ArtifactID == "" || a.Name != "report.md" || a.Sha256 != testArtifactSHA {
		t.Fatalf("artifact = %+v", a)
	}
	if a.TaskID != "task-1" || a.ProjectUID != "proj-1" || a.Source != "worker" {
		t.Fatalf("artifact identity = %+v", a)
	}
	if a.ScopeKind != ArtifactScopeTask || a.ScopeID != "task-1" || a.Kind != ArtifactKindFile || a.State != ArtifactStateActive {
		t.Fatalf("registry fields = %+v", a)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
