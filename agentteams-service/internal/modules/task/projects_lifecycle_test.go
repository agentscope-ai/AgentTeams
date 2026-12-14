// 16 section 10 L579/L580 store-level tests: project lifecycle cascades
// onto workflow instances (pause cascades to workstream, resume releases
// only its own source, replan bumps the instance version) and stale
// version writes conflict.
package task

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

var lifecycleNow = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

func lifecycleProjectRow(status string, raw string, version int) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"project_uid", "project_key", "owner_scope", "owner_team_id", "name", "status",
		"created_by_type", "created_by_id", "pause_sources_json", "version", "created_at", "updated_at",
		"metadata_json",
	}).AddRow("prj1", "prj-key", "team", "team-a", "Proj", status, "user", "owner-1", raw, version, lifecycleNow, lifecycleNow, []byte("{}"))
}

// pauseCascadeSequence mocks a ProjectAction whose instance cascade runs:
// projects SELECT/UPDATE, instance lookup, instance UPDATE, event seq/insert,
// audit, outbox, commit. It returns the instance-update expectation so a
// test can swap the status filter.
func pauseCascadeSequence(t *testing.T, mock sqlmock.Sqlmock, status, raw string, instanceUpdate, eventType string) {
	t.Helper()
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
		WillReturnRows(lifecycleProjectRow(status, raw, 5))
	mock.ExpectExec("UPDATE projects SET status").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery("SELECT instance_id FROM workflow_instances WHERE project_uid").
		WillReturnRows(sqlmock.NewRows([]string{"instance_id"}).AddRow("pi1"))
	mock.ExpectExec(instanceUpdate).
		WillReturnResult(sqlmock.NewResult(2, 1))
	mock.ExpectQuery("SELECT COALESCE\\(MAX\\(seq\\), 0\\) \\+ 1 FROM workflow_events").
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(3))
	mock.ExpectExec("INSERT INTO workflow_events").
		WithArgs(sqlmock.AnyArg(), "prj1", "pi1", 3, eventType, "user", "owner-1", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(3, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(4, 1))
	mock.ExpectExec("INSERT INTO task_outbox").
		WillReturnResult(sqlmock.NewResult(5, 1))
	mock.ExpectCommit()
}

func TestProjectActionWorkflowCascade(t *testing.T) {
	owner := Actor{Type: "user", ID: "owner-1"}

	t.Run("pause cascades to all instances", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		pauseCascadeSequence(t, mock, "active", "",
			"UPDATE workflow_instances SET status = 'paused', version = version \\+ 1, updated_at = \\? WHERE project_uid = \\? AND status = 'active'",
			"project_paused")
		s := &Store{DB: db}
		p, err := s.ProjectAction(context.Background(), "prj1", "pause", "user", 0, owner)
		if err != nil {
			t.Fatalf("pause: %v", err)
		}
		if p.Status != "paused" || p.Version != 6 {
			t.Fatalf("project = (%q, %d), want (paused, 6)", p.Status, p.Version)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("resume keeps pause while other sources remain", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
			WillReturnRows(lifecycleProjectRow("paused", "[\"user\",\"team-a\"]", 5))
		mock.ExpectExec("UPDATE projects SET status").
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectQuery("SELECT instance_id FROM workflow_instances WHERE project_uid").
			WillReturnRows(sqlmock.NewRows([]string{"instance_id"}).AddRow("pi1"))
		// sources still hold the pause: no instance update, no workflow event
		mock.ExpectExec("INSERT INTO .*audit_events").
			WillReturnResult(sqlmock.NewResult(2, 1))
		mock.ExpectExec("INSERT INTO task_outbox").
			WillReturnResult(sqlmock.NewResult(3, 1))
		mock.ExpectCommit()
		s := &Store{DB: db}
		p, err := s.ProjectAction(context.Background(), "prj1", "resume", "team-a", 0, owner)
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		if p.Status != "paused" || len(p.PauseSources) != 1 || p.PauseSources[0] != "user" {
			t.Fatalf("project = (%q, %v), want (paused, [user])", p.Status, p.PauseSources)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("last source resume unpauses instances", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		pauseCascadeSequence(t, mock, "paused", "[\"user\"]",
			"UPDATE workflow_instances SET status = 'active', version = version \\+ 1, updated_at = \\? WHERE project_uid = \\? AND status = 'paused'",
			"project_resumed")
		s := &Store{DB: db}
		p, err := s.ProjectAction(context.Background(), "prj1", "resume", "user", 0, owner)
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		if p.Status != "active" || len(p.PauseSources) != 0 {
			t.Fatalf("project = (%q, %v), want (active, [])", p.Status, p.PauseSources)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("replan bumps project instance version without status change", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		pauseCascadeSequence(t, mock, "active", "",
			"UPDATE workflow_instances SET version = version \\+ 1, updated_at = \\? WHERE project_uid = \\? AND scope = 'project'",
			"project_replanned")
		s := &Store{DB: db}
		p, err := s.ProjectAction(context.Background(), "prj1", "replan", "user", 0, owner)
		if err != nil {
			t.Fatalf("replan: %v", err)
		}
		if p.Status != "active" || p.Version != 6 {
			t.Fatalf("project = (%q, %d), want (active, 6)", p.Status, p.Version)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("stale version conflicts before any write", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
			WillReturnRows(lifecycleProjectRow("active", "", 5))
		mock.ExpectRollback()
		s := &Store{DB: db}
		_, err = s.ProjectAction(context.Background(), "prj1", "pause", "user", 4, owner)
		if !errors.Is(err, ErrVersionConflict) {
			t.Fatalf("err = %v, want ErrVersionConflict", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("project without workflow skips cascade", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
			WillReturnRows(lifecycleProjectRow("active", "", 5))
		mock.ExpectExec("UPDATE projects SET status").
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectQuery("SELECT instance_id FROM workflow_instances WHERE project_uid").
			WillReturnError(sql.ErrNoRows)
		mock.ExpectExec("INSERT INTO .*audit_events").
			WillReturnResult(sqlmock.NewResult(2, 1))
		mock.ExpectExec("INSERT INTO task_outbox").
			WillReturnResult(sqlmock.NewResult(3, 1))
		mock.ExpectCommit()
		s := &Store{DB: db}
		if _, err := s.ProjectAction(context.Background(), "prj1", "pause", "user", 0, owner); err != nil {
			t.Fatalf("pause: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}
