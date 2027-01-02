// F2 store-level tests: workstream lazy generation (U6), idempotency,
// team-partition reads (16 section 10: cross-team 404), and list scoping.
package task

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

func TestEnsureWorkstreamInstance(t *testing.T) {
	t.Run("lazy chain creates project instance and workstream", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT instance_id FROM workflow_instances WHERE project_uid").
			WithArgs("p1", "default").
			WillReturnError(sql.ErrNoRows)
		mock.ExpectExec("INSERT INTO workflow_instances \\(instance_id, project_uid, scope, instance_key").
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec("INSERT INTO workflow_events.*'instantiated'").
			WillReturnResult(sqlmock.NewResult(2, 1))
		// the projects row is linked to the default instance in
		// the same transaction, before the workstream section runs (generated
		// instance id → no arg assertion).
		mock.ExpectExec("UPDATE projects SET workflow_instance_id").
			WillReturnResult(sqlmock.NewResult(2, 1))
		mock.ExpectQuery("scope = \\? AND team_uid").
			WithArgs("p1", "workstream", "team-a", "team-team-a").
			WillReturnError(sql.ErrNoRows)
		mock.ExpectExec("INSERT INTO workflow_instances \\(instance_id, project_uid, team_uid, parent_instance_id").
			WillReturnResult(sqlmock.NewResult(3, 1))
		mock.ExpectExec("INSERT INTO workflow_events.*'workstream_created'").
			WillReturnResult(sqlmock.NewResult(4, 1))
		mock.ExpectExec("INSERT INTO workflow_nodes.*ON DUPLICATE KEY UPDATE").
			WillReturnResult(sqlmock.NewResult(5, 1))
		mock.ExpectCommit()
		rep, err := s.EnsureWorkstreamInstance(context.Background(), "p1", "team-a", Actor{ID: "u1"})
		if err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		if !rep.Created || !rep.ProjectInstanceCreated {
			t.Fatalf("rep = %+v, want both created", rep)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
	t.Run("idempotent second call", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT instance_id FROM workflow_instances WHERE project_uid").
			WithArgs("p1", "default").
			WillReturnRows(sqlmock.NewRows([]string{"instance_id"}).AddRow("pi1"))
		// idempotent path re-asserts the projects link before
		// the workstream section.
		mock.ExpectExec("UPDATE projects SET workflow_instance_id").
			WithArgs("pi1", "p1", "pi1").
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectQuery("scope = \\? AND team_uid").
			WithArgs("p1", "workstream", "team-a", "team-team-a").
			WillReturnRows(sqlmock.NewRows([]string{"instance_id"}).AddRow("ws1"))
		mock.ExpectExec("INSERT INTO workflow_nodes.*ON DUPLICATE KEY UPDATE").
			WillReturnResult(sqlmock.NewResult(6, 1))
		mock.ExpectCommit()
		rep, err := s.EnsureWorkstreamInstance(context.Background(), "p1", "team-a", Actor{ID: "u1"})
		if err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		if rep.Created || rep.ProjectInstanceCreated {
			t.Fatalf("rep = %+v, want no creation", rep)
		}
		if rep.InstanceID != "ws1" || rep.ProjectInstanceID != "pi1" {
			t.Fatalf("ids = %+v, want ws1/pi1", rep)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
	t.Run("blank team rejected", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectBegin()
		mock.ExpectRollback()
		if _, err := s.EnsureWorkstreamInstance(context.Background(), "p1", "  ", Actor{ID: "u1"}); err == nil {
			t.Fatal("want error for blank team")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}

func TestGetWorkstreamInstance(t *testing.T) {
	instanceRows := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"instance_id", "project_uid", "team_uid", "parent_instance_id", "status", "version", "owner"}).
			AddRow("ws1", "p1", "team-b", "pi1", "active", 1, "team-a")
	}
	lookup := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery("SELECT wi\\.instance_id, wi\\.project_uid, wi\\.team_uid").
			WithArgs("p1", "workstream", "team-b", "team-team-b").
			WillReturnRows(instanceRows())
	}
	t.Run("own team", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		lookup(mock)
		mock.ExpectQuery("SELECT node_key, title, status").
			WillReturnRows(sqlmock.NewRows([]string{"node_key", "title", "status", "task_id"}).AddRow("t1", "Task one", "planned", "t1"))
		mock.ExpectQuery("SELECT from_node, to_node FROM workflow_edges").
			WillReturnRows(sqlmock.NewRows([]string{"from_node", "to_node"}))
		v, err := s.GetWorkstreamInstance(context.Background(), "p1", "team-b", "team-b")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if v.InstanceID != "ws1" || len(v.Nodes) != 1 || v.Nodes[0].TaskID != "t1" {
			t.Fatalf("view = %+v", v)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
	t.Run("owner team without all-access is 404", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		lookup(mock)
		if _, err := s.GetWorkstreamInstance(context.Background(), "p1", "team-b", "team-a"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
	t.Run("explicit all-access allows project owner/admin", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		lookup(mock)
		mock.ExpectQuery("SELECT node_key, title, status").
			WillReturnRows(sqlmock.NewRows([]string{"node_key", "title", "status", "task_id"}))
		mock.ExpectQuery("SELECT from_node, to_node FROM workflow_edges").
			WillReturnRows(sqlmock.NewRows([]string{"from_node", "to_node"}))
		if _, err := s.GetWorkstreamInstance(context.Background(), "p1", "team-b", "team-a", true); err != nil {
			t.Fatalf("Get: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
	t.Run("cross team is 404", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		lookup(mock)
		if _, err := s.GetWorkstreamInstance(context.Background(), "p1", "team-b", "team-c"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
	t.Run("empty caller is 404 fail-closed", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		lookup(mock)
		if _, err := s.GetWorkstreamInstance(context.Background(), "p1", "team-b", ""); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
	t.Run("missing instance is 404", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectQuery("SELECT wi\\.instance_id, wi\\.project_uid, wi\\.team_uid").
			WithArgs("p1", "workstream", "team-b", "team-team-b").
			WillReturnError(sql.ErrNoRows)
		if _, err := s.GetWorkstreamInstance(context.Background(), "p1", "team-b", "team-b"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}

func TestListProjectWorkstreams(t *testing.T) {
	t.Run("owner team without all-access sees only own", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectQuery("FROM projects WHERE project_uid").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"owner"}).AddRow("team-a"))
		mock.ExpectQuery("SELECT wi\\.instance_id, wi\\.team_uid").
			WillReturnRows(sqlmock.NewRows([]string{"instance_id", "team_uid", "status", "version", "node_count"}).
				AddRow("ws1", "team-a", "active", 1, 2).
				AddRow("ws2", "team-b", "active", 1, 5))
		out, err := s.ListProjectWorkstreams(context.Background(), "p1", "team-a")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(out) != 1 || out[0].TeamID != "team-a" {
			t.Fatalf("out = %+v, want only team-a", out)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
	t.Run("explicit all-access sees all", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectQuery("FROM projects WHERE project_uid").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"owner"}).AddRow("team-a"))
		mock.ExpectQuery("SELECT wi\\.instance_id, wi\\.team_uid").
			WillReturnRows(sqlmock.NewRows([]string{"instance_id", "team_uid", "status", "version", "node_count"}).
				AddRow("ws1", "team-a", "active", 1, 2).
				AddRow("ws2", "team-b", "active", 1, 5))
		out, err := s.ListProjectWorkstreams(context.Background(), "p1", "team-a", true)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(out) != 2 {
			t.Fatalf("len = %d, want 2", len(out))
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
	t.Run("member team sees only own", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectQuery("FROM projects WHERE project_uid").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"owner"}).AddRow("team-a"))
		mock.ExpectQuery("SELECT wi\\.instance_id, wi\\.team_uid").
			WillReturnRows(sqlmock.NewRows([]string{"instance_id", "team_uid", "status", "version", "node_count"}).
				AddRow("ws1", "team-a", "active", 1, 2).
				AddRow("ws2", "team-b", "active", 1, 5))
		out, err := s.ListProjectWorkstreams(context.Background(), "p1", "team-b")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(out) != 1 || out[0].TeamID != "team-b" {
			t.Fatalf("out = %+v, want only team-b", out)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
	t.Run("empty caller is 404 fail-closed", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectQuery("FROM projects WHERE project_uid").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"owner"}).AddRow("team-a"))
		if _, err := s.ListProjectWorkstreams(context.Background(), "p1", ""); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
	t.Run("missing project is 404", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectQuery("FROM projects WHERE project_uid").
			WithArgs("p1").
			WillReturnError(sql.ErrNoRows)
		if _, err := s.ListProjectWorkstreams(context.Background(), "p1", "team-a"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}

// TestCreateLazyWorkstream pins the U6 hook: the first task created for a
// project dispatch team creates the workstream instance in the same
// transaction as the task row.
func TestCreateLazyWorkstream(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	s := &Store{DB: db}
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO tasks").WillReturnResult(sqlmock.NewResult(1, 1))
	// Project instance already exists (created by an earlier import).
	mock.ExpectQuery("SELECT instance_id FROM workflow_instances WHERE project_uid").
		WithArgs("p1", "default").
		WillReturnRows(sqlmock.NewRows([]string{"instance_id"}).AddRow("pi1"))
	// the projects row carries the default instance link in
	// the same transaction, before the workstream section runs.
	mock.ExpectExec("UPDATE projects SET workflow_instance_id").
		WithArgs("pi1", "p1", "pi1").
		WillReturnResult(sqlmock.NewResult(4, 1))
	// The workstream does not exist yet: create it + event + node.
	mock.ExpectQuery("scope = \\? AND team_uid").
		WithArgs("p1", "workstream", "team-a", "team-team-a").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("INSERT INTO workflow_instances \\(instance_id, project_uid, team_uid, parent_instance_id").
		WillReturnResult(sqlmock.NewResult(2, 1))
	mock.ExpectExec("INSERT INTO workflow_events.*'workstream_created'").
		WillReturnResult(sqlmock.NewResult(3, 1))
	mock.ExpectExec("INSERT INTO workflow_nodes.*child_instance_id.*ON DUPLICATE KEY UPDATE").
		WillReturnResult(sqlmock.NewResult(4, 1))
	// A1 : the task's node in the workstream instance, then the
	// back-link on the task row (same transaction).
	mock.ExpectExec("INSERT INTO workflow_nodes \\(instance_id, node_key, node_type, title, status, task_id").
		WithArgs(sqlmock.AnyArg(), "t1", "first team task", "planned", "t1", sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectExec("UPDATE tasks SET workflow_instance_id").
		WithArgs(sqlmock.AnyArg(), "t1", "t1").
		WillReturnResult(sqlmock.NewResult(8, 1))
	// The task event and the audit record.
	mock.ExpectQuery("SELECT COALESCE\\(MAX\\(seq\\), 0\\) \\+ 1 FROM task_events").
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec("INSERT INTO task_events").WillReturnResult(sqlmock.NewResult(5, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(6, 1))
	mock.ExpectCommit()
	tk := &Task{ID: "t1", ProjectUID: "p1", TeamID: "team-a", Title: "first team task"}
	created, err := s.Create(context.Background(), tk, Actor{ID: "u1"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// The back-link points at the freshly created WORKSTREAM instance (a new
	// ULID, not the project instance pi1) with node_key = task id.
	if created.WorkflowInstanceID == "" || created.WorkflowNodeKey != "t1" {
		t.Fatalf("link = (%q, %q), want (non-empty workstream id, t1)", created.WorkflowInstanceID, created.WorkflowNodeKey)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// linkedTaskRow is taskRow (restore_planner_test.go) with the A1 workflow
// link populated, for the Transition node-sync tests.
func linkedTaskRow(status string, version int64, wfInstance, wfNodeKey string) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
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
	}).AddRow(
		"task-1", "proj-1", nil, nil, "live title", "live desc", status, 2,
		nil, nil, nil, nil, nil, nil, 1, version,
		"", "", "", nil, "", []byte("null"), "", "dup", "task-2", plannerNow, "", plannerNow, plannerNow,
		nil, nil, nil, nil, nil, 0, 0,
		"main", "team-1", "", "team", "team-1",
		[]byte("[]"), 3, "none", 0,
		wfInstance, wfNodeKey,
		[]byte("null"), "", "", "", "", "", "", nil,
	)
}

// TestTransitionSyncsWorkflowNode (16 section 10 L578: node state and task
// state update in the same transaction): a linked task's transition updates
// the workflow node status inside the same tx; an unlinked task does not
// touch workflow_nodes at all.
func TestTransitionSyncsWorkflowNode(t *testing.T) {
	t.Run("linked", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT .* FROM tasks WHERE id = \\? FOR UPDATE").
			WithArgs("task-1").
			WillReturnRows(linkedTaskRow("assigned", 5, "wi1", "task-1"))
		mock.ExpectQuery("SELECT COUNT\\(\\*\\), COALESCE\\(SUM\\(CASE WHEN status").
			WithArgs("task-1").
			WillReturnRows(sqlmock.NewRows([]string{"total", "unfinished"}).AddRow(0, 0))
		mock.ExpectQuery("SELECT status FROM projects WHERE project_uid = \\?").
			WithArgs("proj-1").
			WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("active"))
		mock.ExpectExec("UPDATE tasks SET status = \\?, version = version \\+ 1").
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec("UPDATE workflow_nodes SET status = \\?, updated_at = \\?, version = version \\+ 1 WHERE instance_id = \\? AND node_key = \\?").
			WithArgs("in_progress", sqlmock.AnyArg(), "wi1", "task-1").
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectQuery("SELECT COALESCE\\(MAX\\(seq\\), 0\\) \\+ 1 FROM task_events").
			WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
		mock.ExpectExec("INSERT INTO task_events").WillReturnResult(sqlmock.NewResult(2, 1))
		mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(3, 1))
		mock.ExpectExec("INSERT INTO task_outbox").WillReturnResult(sqlmock.NewResult(4, 1))
		mock.ExpectQuery("SELECT COALESCE\\(MAX\\(seq\\), 0\\) \\+ 1 FROM task_checkpoints").
			WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
		mock.ExpectExec("INSERT INTO task_checkpoints").WillReturnResult(sqlmock.NewResult(5, 1))
		mock.ExpectQuery("SELECT checkpoint_id FROM task_checkpoints WHERE task_id").
			WillReturnRows(sqlmock.NewRows([]string{"checkpoint_id"}))
		mock.ExpectCommit()
		got, err := s.Transition(context.Background(), "task-1", ActionStart, Actor{ID: "u1"}, TransitionOpts{})
		if err != nil {
			t.Fatalf("Transition: %v", err)
		}
		if got.Status != StateInProgress {
			t.Fatalf("status = %q, want in_progress", got.Status)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
	t.Run("unlinked", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT .* FROM tasks WHERE id = \\? FOR UPDATE").
			WithArgs("task-1").
			WillReturnRows(linkedTaskRow("assigned", 5, "", ""))
		mock.ExpectQuery("SELECT COUNT\\(\\*\\), COALESCE\\(SUM\\(CASE WHEN status").
			WithArgs("task-1").
			WillReturnRows(sqlmock.NewRows([]string{"total", "unfinished"}).AddRow(0, 0))
		mock.ExpectQuery("SELECT status FROM projects WHERE project_uid = \\?").
			WithArgs("proj-1").
			WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("active"))
		mock.ExpectExec("UPDATE tasks SET status = \\?, version = version \\+ 1").
			WillReturnResult(sqlmock.NewResult(1, 1))
		// No workflow_nodes expectation: the unlinked task must not touch it.
		mock.ExpectQuery("SELECT COALESCE\\(MAX\\(seq\\), 0\\) \\+ 1 FROM task_events").
			WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
		mock.ExpectExec("INSERT INTO task_events").WillReturnResult(sqlmock.NewResult(2, 1))
		mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(3, 1))
		mock.ExpectExec("INSERT INTO task_outbox").WillReturnResult(sqlmock.NewResult(4, 1))
		mock.ExpectQuery("SELECT COALESCE\\(MAX\\(seq\\), 0\\) \\+ 1 FROM task_checkpoints").
			WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
		mock.ExpectExec("INSERT INTO task_checkpoints").WillReturnResult(sqlmock.NewResult(5, 1))
		mock.ExpectQuery("SELECT checkpoint_id FROM task_checkpoints WHERE task_id").
			WillReturnRows(sqlmock.NewRows([]string{"checkpoint_id"}))
		mock.ExpectCommit()
		if _, err := s.Transition(context.Background(), "task-1", ActionStart, Actor{ID: "u1"}, TransitionOpts{}); err != nil {
			t.Fatalf("Transition: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}
