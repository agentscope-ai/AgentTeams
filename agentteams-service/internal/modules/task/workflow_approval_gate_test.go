// C5 L582): the approval-node gate — DecideWorkflowApproval runs
// the role/quorum evaluation in one transaction: pending -> in_progress on
// the first decision, quorum completion, rejection blocks, role gate and
// viewer 403, self-review allowed, settled node 409, duplicate request
// 1062 -> 409.
package task

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	gomysql "github.com/go-sql-driver/mysql"
)

var approvalNow = time.Date(2026, 11, 20, 11, 0, 0, 0, time.UTC)

// approvalStore builds a Store with a fixed clock.
func approvalStore(db *sql.DB) *Store {
	return &Store{DB: db, Now: func() time.Time { return approvalNow }}
}

// approvalNodeRows is one workflow_nodes row (an approval node) as read by
// the gate's SELECT ... FOR UPDATE.
func approvalNodeRows(status, config, assignee string, version int64) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"node_type", "status", "assignee_type", "assignee_id",
		"config_json", "entered_at", "completed_at", "version",
	}).AddRow("approval", status, "user", assignee, config, nil, nil, version)
}

// expectApprovalACL mocks Store.LoadProjectACL for prj1: owner owner-1,
// owner team team-a, plus the given members and team access modes.
func expectApprovalACL(mock sqlmock.Sqlmock, members, teams [][2]string) {
	mock.ExpectQuery("FROM projects WHERE project_uid").
		WithArgs("prj1").
		WillReturnRows(sqlmock.NewRows([]string{"owner_scope", "owner_type", "owner_id", "owner_team_id"}).
			AddRow("team", "user", "owner-1", "team-a"))
	rows := sqlmock.NewRows([]string{"principal_uid", "role"})
	for _, m := range members {
		rows.AddRow(m[0], m[1])
	}
	mock.ExpectQuery("FROM project_members WHERE project_uid").
		WithArgs("prj1").
		WillReturnRows(rows)
	trows := sqlmock.NewRows([]string{"team_uid", "access_mode"})
	for _, tm := range teams {
		trows.AddRow(tm[0], tm[1])
	}
	mock.ExpectQuery("FROM project_teams WHERE project_uid").
		WithArgs("prj1").
		WillReturnRows(trows)
}

// expectApprovalEvent mocks one workflow_events append of the gate (seq
// query + insert). event_type is a ? placeholder in the INSERT, so it is
// verified through WithArgs.
func expectApprovalEvent(mock sqlmock.Sqlmock, seq int64, eventType, fromStatus, toStatus string, c Caller) {
	mock.ExpectQuery("SELECT COALESCE\\(MAX\\(seq\\), 0\\) \\+ 1 FROM workflow_events").
		WithArgs("pi1").
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(seq))
	mock.ExpectExec("INSERT INTO workflow_events").
		WithArgs(sqlmock.AnyArg(), "prj1", "pi1", seq, eventType, "approve-1", fromStatus, toStatus,
			c.ActorType, c.ActorID, nullStr(c.OnBehalfOfID), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
}

// expectApprovalDecision mocks the decision-row insert; the test callers
// carry no comment and no request id, so both are nil.
func expectApprovalDecision(mock sqlmock.Sqlmock, reviewer, decision string) {
	mock.ExpectExec("INSERT INTO workflow_approvals").
		WithArgs(sqlmock.AnyArg(), "prj1", "pi1", "approve-1", reviewer, decision, nil, nil, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
}

// expectQuorumRead mocks the gate's decision re-read after the insert.
func expectQuorumRead(mock sqlmock.Sqlmock, decisions [][2]string) {
	rows := sqlmock.NewRows([]string{"reviewer_uid", "decision"})
	for _, d := range decisions {
		rows.AddRow(d[0], d[1])
	}
	mock.ExpectQuery("SELECT reviewer_uid, decision FROM workflow_approvals WHERE instance_id").
		WithArgs("pi1", "approve-1").
		WillReturnRows(rows)
}

func TestDecideWorkflowApprovalGate(t *testing.T) {
	owner := Caller{ActorType: "user", ActorID: "owner-1"}
	members := [][2]string{
		{"owner-1", "owner"}, {"rev-1", "reviewer"},
		{"mem-1", "member"}, {"view-1", "viewer"},
	}

	t.Run("first decision on pending node, quorum 1, completes", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		mock.ExpectBegin()
		mock.ExpectQuery("FROM workflow_nodes WHERE instance_id").
			WithArgs("pi1", "approve-1").
			WillReturnRows(approvalNodeRows("pending", `{"quorum": 1}`, "agent-1", 5))
		expectApprovalACL(mock, members, nil)
		mock.ExpectExec("UPDATE workflow_nodes SET status = 'in_progress'").
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "pi1", "approve-1").
			WillReturnResult(sqlmock.NewResult(1, 1))
		expectApprovalEvent(mock, 1, "approval_started", "pending", "in_progress", owner)
		expectApprovalDecision(mock, "owner-1", "approved")
		expectQuorumRead(mock, [][2]string{{"owner-1", "approved"}})
		mock.ExpectExec("UPDATE workflow_nodes SET status = 'completed'").
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "pi1", "approve-1").
			WillReturnResult(sqlmock.NewResult(2, 1))
		expectApprovalEvent(mock, 2, "approval_passed", "in_progress", "completed", owner)
		mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		s := approvalStore(db)
		a, err := s.DecideWorkflowApproval(context.Background(), "prj1", "pi1", "approve-1", owner, "approved", "", "")
		if err != nil {
			t.Fatalf("decide: %v", err)
		}
		if a.NodeStatus != "completed" || a.ReviewerID != "owner-1" || a.ApprovalID == "" {
			t.Fatalf("a = %+v, want completed/owner-1 with an id", a)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	// C5 进入态放宽: Instantiate seeds every node 'planned', so the first
	// decision on a planned approval node enters in_progress (event
	// from_status='planned') and then runs the gate.
	t.Run("planned node first decision enters in_progress", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		mock.ExpectBegin()
		mock.ExpectQuery("FROM workflow_nodes WHERE instance_id").
			WithArgs("pi1", "approve-1").
			WillReturnRows(approvalNodeRows("planned", "{\"quorum\": 1}", "agent-1", 1))
		expectApprovalACL(mock, members, nil)
		mock.ExpectExec("UPDATE workflow_nodes SET status = 'in_progress'").
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "pi1", "approve-1").
			WillReturnResult(sqlmock.NewResult(1, 1))
		expectApprovalEvent(mock, 1, "approval_started", "planned", "in_progress", owner)
		expectApprovalDecision(mock, "owner-1", "approved")
		expectQuorumRead(mock, [][2]string{{"owner-1", "approved"}})
		mock.ExpectExec("UPDATE workflow_nodes SET status = 'completed'").
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "pi1", "approve-1").
			WillReturnResult(sqlmock.NewResult(2, 1))
		expectApprovalEvent(mock, 2, "approval_passed", "in_progress", "completed", owner)
		mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		s := approvalStore(db)
		a, err := s.DecideWorkflowApproval(context.Background(), "prj1", "pi1", "approve-1", owner, "approved", "", "")
		if err != nil {
			t.Fatalf("decide: %v", err)
		}
		if a.NodeStatus != "completed" {
			t.Fatalf("NodeStatus = %q, want completed (planned entry)", a.NodeStatus)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("quorum 2, first approved vote leaves node in_progress", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		mock.ExpectBegin()
		mock.ExpectQuery("FROM workflow_nodes WHERE instance_id").
			WithArgs("pi1", "approve-1").
			WillReturnRows(approvalNodeRows("pending", `{"quorum": 2}`, "agent-1", 5))
		expectApprovalACL(mock, members, nil)
		mock.ExpectExec("UPDATE workflow_nodes SET status = 'in_progress'").
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "pi1", "approve-1").
			WillReturnResult(sqlmock.NewResult(1, 1))
		expectApprovalEvent(mock, 1, "approval_started", "pending", "in_progress", owner)
		expectApprovalDecision(mock, "owner-1", "approved")
		expectQuorumRead(mock, [][2]string{{"owner-1", "approved"}})
		mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		s := approvalStore(db)
		a, err := s.DecideWorkflowApproval(context.Background(), "prj1", "pi1", "approve-1", owner, "approved", "", "")
		if err != nil {
			t.Fatalf("decide: %v", err)
		}
		if a.NodeStatus != "in_progress" {
			t.Fatalf("NodeStatus = %q, want in_progress (1 of 2 votes)", a.NodeStatus)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("quorum 2, second approved vote completes", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		reviewer := Caller{ActorType: "user", ActorID: "rev-1"}
		mock.ExpectBegin()
		mock.ExpectQuery("FROM workflow_nodes WHERE instance_id").
			WithArgs("pi1", "approve-1").
			WillReturnRows(approvalNodeRows("in_progress", `{"quorum": 2}`, "agent-1", 6))
		expectApprovalACL(mock, members, nil)
		expectApprovalDecision(mock, "rev-1", "approved")
		expectQuorumRead(mock, [][2]string{{"owner-1", "approved"}, {"rev-1", "approved"}})
		mock.ExpectExec("UPDATE workflow_nodes SET status = 'completed'").
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "pi1", "approve-1").
			WillReturnResult(sqlmock.NewResult(2, 1))
		expectApprovalEvent(mock, 2, "approval_passed", "in_progress", "completed", reviewer)
		mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		s := approvalStore(db)
		a, err := s.DecideWorkflowApproval(context.Background(), "prj1", "pi1", "approve-1", reviewer, "approved", "", "")
		if err != nil {
			t.Fatalf("decide: %v", err)
		}
		if a.NodeStatus != "completed" {
			t.Fatalf("NodeStatus = %q, want completed (2 of 2 votes)", a.NodeStatus)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("rejected decision blocks the node", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		mock.ExpectBegin()
		mock.ExpectQuery("FROM workflow_nodes WHERE instance_id").
			WithArgs("pi1", "approve-1").
			WillReturnRows(approvalNodeRows("pending", "", "agent-1", 5))
		expectApprovalACL(mock, members, nil)
		mock.ExpectExec("UPDATE workflow_nodes SET status = 'in_progress'").
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "pi1", "approve-1").
			WillReturnResult(sqlmock.NewResult(1, 1))
		expectApprovalEvent(mock, 1, "approval_started", "pending", "in_progress", owner)
		expectApprovalDecision(mock, "owner-1", "rejected")
		mock.ExpectExec("UPDATE workflow_nodes SET status = 'blocked'").
			WithArgs(sqlmock.AnyArg(), "pi1", "approve-1").
			WillReturnResult(sqlmock.NewResult(2, 1))
		expectApprovalEvent(mock, 2, "approval_rejected", "in_progress", "blocked", owner)
		mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		s := approvalStore(db)
		a, err := s.DecideWorkflowApproval(context.Background(), "prj1", "pi1", "approve-1", owner, "rejected", "", "")
		if err != nil {
			t.Fatalf("decide: %v", err)
		}
		if a.NodeStatus != "blocked" {
			t.Fatalf("NodeStatus = %q, want blocked", a.NodeStatus)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("role gate: reviewer role is forbidden", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		reviewer := Caller{ActorType: "user", ActorID: "rev-1"}
		mock.ExpectBegin()
		mock.ExpectQuery("FROM workflow_nodes WHERE instance_id").
			WithArgs("pi1", "approve-1").
			WillReturnRows(approvalNodeRows("pending", `{"roles": ["owner", "admin"]}`, "agent-1", 5))
		expectApprovalACL(mock, members, nil)
		mock.ExpectRollback()
		s := approvalStore(db)
		if _, err := s.DecideWorkflowApproval(context.Background(), "prj1", "pi1", "approve-1", reviewer, "approved", "", ""); !errors.Is(err, ErrForbidden) {
			t.Fatalf("err = %v, want ErrForbidden (role gate)", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("viewer caller is forbidden", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		viewer := Caller{ActorType: "user", ActorID: "view-1"}
		mock.ExpectBegin()
		mock.ExpectQuery("FROM workflow_nodes WHERE instance_id").
			WithArgs("pi1", "approve-1").
			WillReturnRows(approvalNodeRows("pending", "", "agent-1", 5))
		expectApprovalACL(mock, members, nil)
		mock.ExpectRollback()
		s := approvalStore(db)
		if _, err := s.DecideWorkflowApproval(context.Background(), "prj1", "pi1", "approve-1", viewer, "approved", "", ""); !errors.Is(err, ErrForbidden) {
			t.Fatalf("err = %v, want ErrForbidden (viewer)", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("self-review: caller is the node assignee, allowed", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		mock.ExpectBegin()
		mock.ExpectQuery("FROM workflow_nodes WHERE instance_id").
			WithArgs("pi1", "approve-1").
			WillReturnRows(approvalNodeRows("pending", `{"quorum": 1}`, "owner-1", 5))
		expectApprovalACL(mock, members, nil)
		mock.ExpectExec("UPDATE workflow_nodes SET status = 'in_progress'").
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "pi1", "approve-1").
			WillReturnResult(sqlmock.NewResult(1, 1))
		expectApprovalEvent(mock, 1, "approval_started", "pending", "in_progress", owner)
		expectApprovalDecision(mock, "owner-1", "approved")
		expectQuorumRead(mock, [][2]string{{"owner-1", "approved"}})
		mock.ExpectExec("UPDATE workflow_nodes SET status = 'completed'").
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "pi1", "approve-1").
			WillReturnResult(sqlmock.NewResult(2, 1))
		expectApprovalEvent(mock, 2, "approval_passed", "in_progress", "completed", owner)
		mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectCommit()
		s := approvalStore(db)
		a, err := s.DecideWorkflowApproval(context.Background(), "prj1", "pi1", "approve-1", owner, "approved", "", "")
		if err != nil {
			t.Fatalf("decide: %v", err)
		}
		if a.NodeStatus != "completed" {
			t.Fatalf("NodeStatus = %q, want completed (self-review allowed)", a.NodeStatus)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("settled node is a conflict without writes", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		mock.ExpectBegin()
		mock.ExpectQuery("FROM workflow_nodes WHERE instance_id").
			WithArgs("pi1", "approve-1").
			WillReturnRows(approvalNodeRows("completed", `{"quorum": 1}`, "agent-1", 7))
		mock.ExpectRollback()
		s := approvalStore(db)
		if _, err := s.DecideWorkflowApproval(context.Background(), "prj1", "pi1", "approve-1", owner, "approved", "", ""); !errors.Is(err, ErrApprovalSettled) {
			t.Fatalf("err = %v, want ErrApprovalSettled", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("duplicate decision on the same request is 1062", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		mock.ExpectBegin()
		mock.ExpectQuery("FROM workflow_nodes WHERE instance_id").
			WithArgs("pi1", "approve-1").
			WillReturnRows(approvalNodeRows("pending", `{"quorum": 1}`, "agent-1", 5))
		expectApprovalACL(mock, members, nil)
		mock.ExpectExec("UPDATE workflow_nodes SET status = 'in_progress'").
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "pi1", "approve-1").
			WillReturnResult(sqlmock.NewResult(1, 1))
		expectApprovalEvent(mock, 1, "approval_started", "pending", "in_progress", owner)
		mock.ExpectExec("INSERT INTO workflow_approvals").
			WithArgs(sqlmock.AnyArg(), "prj1", "pi1", "approve-1", "owner-1", "approved", nil, nil, sqlmock.AnyArg()).
			WillReturnError(&gomysql.MySQLError{Number: 1062, Message: "Duplicate entry 'pi1-approve-1-owner-1-req-1' for key 'uk_workflow_approval'"})
		mock.ExpectRollback()
		s := approvalStore(db)
		if _, err := s.DecideWorkflowApproval(context.Background(), "prj1", "pi1", "approve-1", owner, "approved", "", ""); !errors.Is(err, ErrApprovalDuplicate) {
			t.Fatalf("err = %v, want ErrApprovalDuplicate", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}
