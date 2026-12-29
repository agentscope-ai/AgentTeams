package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// tests: the restore/resume/reopen planner and the plan-based
// RestoreCheckpoint / ReopenTask store paths.

var plannerNow = time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)

func fixedStore(t *testing.T, db *sql.DB) *Store {
	t.Helper()
	s := NewStore(db)
	s.Now = func() time.Time { return plannerNow }
	return s
}

// taskRow builds one row of the 54-column task SELECT (: metadata_json +
// the five (c)/(b) lineage columns at the tail). Nullable columns are
// nil; the COALESCE'd columns must be empty strings, not nil (sqlmock does
// not apply the SELECT expression).
func taskRow(status string, version int64) *sqlmock.Rows {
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
		"", "",
		[]byte("null"), "", "", "", "", "", "", nil,
	)
}

func cpStateJSON(t *testing.T, status, title string) []byte {
	t.Helper()
	raw, err := json.Marshal(checkpointState{Status: status, Title: title, Description: "live desc", Priority: 2, Version: 1})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func approvalRow(id, subjectID, action, status, resolvedRole string) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"approval_id", "subject_type", "subject_id", "action", "requested_by_uid", "reason", "required_role", "quorum",
		"approver_type", "status", "approver_uid", "comment", "decision", "resolved_role", "resolved_via", "resolved_actor",
		"version", "expires_at", "decided_at", "created_at",
	}).AddRow(id, "task", subjectID, action, "req-1", "", "", 1, "", status, "", "", "", resolvedRole, "", "", 1, nil, nil, plannerNow)
}

func expectTaskAndCheckpoint(mock sqlmock.Sqlmock, status string, version int64, cp []byte) {
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).
		WithArgs("task-1").
		WillReturnRows(taskRow(status, version))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT state_json FROM task_checkpoints WHERE task_id = ? AND checkpoint_id = ?")).
		WithArgs("task-1", "cp-1").
		WillReturnRows(sqlmock.NewRows([]string{"state_json"}).AddRow(cp))
}

func expectApproval(mock sqlmock.Sqlmock, id, subjectID, action, status, resolvedRole string) {
	mock.ExpectQuery(regexp.QuoteMeta("FROM approvals WHERE approval_id = ?")).
		WithArgs(id).
		WillReturnRows(approvalRow(id, subjectID, action, status, resolvedRole))
}

func expectAudit(mock sqlmock.Sqlmock) {
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO ops.audit_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
}

func expectEventPair(mock sqlmock.Sqlmock, taskID string) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WithArgs(taskID).
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).
		WillReturnResult(sqlmock.NewResult(1, 1))
}

func expectPreRestoreSnapshot(mock sqlmock.Sqlmock) {
	mock.ExpectExec(regexp.QuoteMeta("UPDATE task_checkpoints SET pinned = 1")).
		WithArgs("task-1", "cp-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_checkpoints WHERE task_id = ?")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(2))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_checkpoints")).
		WillReturnResult(sqlmock.NewResult(1, 1))
}

// TestPlanRestoreKinds is the pure planner table: every non-terminal state is
// a field-only rollback (no approval, no status move), blocked is a resume,
// completed/cancelled/revision are reopens, and an invalid checkpoint status
// blocks the plan. Blocked must branch before the generic terminal case even
// though it is terminal.
func TestPlanRestoreKinds(t *testing.T) {
	mk := func(from State) *Task {
		return &Task{ID: "task-1", Status: from, Title: "new title", Description: "new desc", Priority: 5,
			AssigneeType: "worker", AssigneeID: "w-1", Version: 3}
	}
	cases := []struct {
		name         string
		from         State
		wantKind     PlanKind
		wantTo       State
		wantAllowed  bool
		wantApproval bool
		wantRole     string
	}{
		{"planned field-only", StatePlanned, PlanKindFieldOnly, StatePlanned, true, false, ""},
		{"prepared field-only", StatePrepared, PlanKindFieldOnly, StatePrepared, true, false, ""},
		{"assigned field-only", StateAssigned, PlanKindFieldOnly, StateAssigned, true, false, ""},
		{"in_progress field-only", StateInProgress, PlanKindFieldOnly, StateInProgress, true, false, ""},
		{"submitted field-only", StateSubmitted, PlanKindFieldOnly, StateSubmitted, true, false, ""},
		{"blocked resume", StateBlocked, PlanKindResume, StatePlanned, false, true, ""},
		{"completed reopen", StateCompleted, PlanKindReopen, StatePlanned, false, true, ReopenRequiredRole},
		{"cancelled reopen", StateCancelled, PlanKindReopen, StatePlanned, false, true, ReopenRequiredRole},
		{"revision reopen", StateRevision, PlanKindReopen, StatePlanned, false, true, ReopenRequiredRole},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tk := mk(tc.from)
			cp := checkpointState{Status: string(tc.from), Title: "cp title", Description: "new desc", Priority: 2}
			p := planRestore(tk, cp, Actor{Type: "system", ID: "svc"})
			if p.Kind != tc.wantKind {
				t.Fatalf("kind = %q, want %q", p.Kind, tc.wantKind)
			}
			if p.From != tc.from || p.To != tc.wantTo {
				t.Fatalf("from/to = %s/%s, want %s/%s", p.From, p.To, tc.from, tc.wantTo)
			}
			if p.Allowed != tc.wantAllowed {
				t.Fatalf("allowed = %v, want %v", p.Allowed, tc.wantAllowed)
			}
			if p.RequiredApproval != tc.wantApproval {
				t.Fatalf("required_approval = %v, want %v", p.RequiredApproval, tc.wantApproval)
			}
			if p.RequiredRole != tc.wantRole {
				t.Fatalf("required_role = %q, want %q", p.RequiredRole, tc.wantRole)
			}
			if _, ok := p.FieldChanges["status"]; ok {
				t.Fatalf("field_changes must never carry status: %v", p.FieldChanges)
			}
			if _, ok := p.FieldChanges["title"]; !ok {
				t.Fatalf("title change missing from field_changes: %v", p.FieldChanges)
			}
			if _, ok := p.FieldChanges["priority"]; !ok {
				t.Fatalf("priority change missing from field_changes: %v", p.FieldChanges)
			}
		})
	}

	// Invalid checkpoint status: blocked plan, never executable.
	p := planRestore(mk(StateInProgress), checkpointState{Status: "nope"}, Actor{Type: "system", ID: "svc"})
	if p.Kind != PlanKindBlocked || p.Allowed || len(p.Blockers) != 1 || p.Blockers[0] != "checkpoint_status_invalid" {
		t.Fatalf("invalid cp status plan = %+v, want blocked with checkpoint_status_invalid", p)
	}
}

// TestRestoreFieldOnlyExecute runs the field-only execute path: status stays
// where it is, the target checkpoint is pinned, a pre_restore snapshot is
// taken, and the CAS version guard applies.
func TestRestoreFieldOnlyExecute(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cp := cpStateJSON(t, "in_progress", "cp title")
	expectTaskAndCheckpoint(mock, "in_progress", 3, cp)
	expectPreRestoreSnapshot(mock)
	// 8 args: title, description, priority, assignee_type, assignee_id,
	// updated_at, id, version — no status column for a field-only restore.
	mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET")).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "task-1", int64(3)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	expectEventPair(mock, "task-1")
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO ops.audit_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	s := fixedStore(t, db)
	plan, out, err := s.RestoreCheckpoint(context.Background(), "task-1", "cp-1", "", 0, false, Actor{Type: "system", ID: "svc"})
	if err != nil {
		t.Fatalf("RestoreCheckpoint: %v", err)
	}
	if plan.Kind != PlanKindFieldOnly || plan.From != StateInProgress || plan.To != StateInProgress || !plan.Allowed {
		t.Fatalf("plan = %+v, want allowed field_only in_progress->in_progress", plan)
	}
	if out.Status != StateInProgress || out.Version != 4 || out.Title != "cp title" {
		t.Fatalf("task after restore = status %s version %d title %q", out.Status, out.Version, out.Title)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// TestRestoreFieldOnlyDryRun checks that a field-only dry-run plans without
// any approval lookup or write: begin, read task, read checkpoint, commit.
func TestRestoreFieldOnlyDryRun(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cp := cpStateJSON(t, "in_progress", "cp title")
	expectTaskAndCheckpoint(mock, "in_progress", 3, cp)
	mock.ExpectCommit()

	s := fixedStore(t, db)
	plan, _, err := s.RestoreCheckpoint(context.Background(), "task-1", "cp-1", "", 0, true, Actor{Type: "system", ID: "svc"})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if plan.Kind != PlanKindFieldOnly || !plan.Allowed {
		t.Fatalf("dry-run plan = %+v, want allowed field_only", plan)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations (a dry-run must not touch approvals or writes): %v", err)
	}
}

// TestRestoreDryRunMatchesExecute is the core invariant: dry-run and
// execute share the planner, so both report the same kind/From/To/allowed for
// a gated resume — the dry-run already evaluates the approval gate.
func TestRestoreDryRunMatchesExecute(t *testing.T) {
	// Dry-run: blocked task + approved restore approval.
	db1, mock1, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	cp := cpStateJSON(t, "planned", "cp title")
	expectTaskAndCheckpoint(mock1, "blocked", 2, cp)
	expectApproval(mock1, "appr-1", "task-1", "restore", "approved", "")
	mock1.ExpectCommit()
	s1 := fixedStore(t, db1)
	planDry, _, err := s1.RestoreCheckpoint(context.Background(), "task-1", "cp-1", "appr-1", 0, true, Actor{Type: "system", ID: "svc"})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}

	// Execute: the same plan consumed under the CAS.
	db2, mock2, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	expectTaskAndCheckpoint(mock2, "blocked", 2, cp)
	expectApproval(mock2, "appr-1", "task-1", "restore", "approved", "")
	expectPreRestoreSnapshot(mock2)
	// 9 args for the resume UPDATE (status column present).
	mock2.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET")).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "task-1", int64(2)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	expectEventPair(mock2, "task-1") // task.checkpoint_restored
	expectEventPair(mock2, "task-1") // task.resumed
	mock2.ExpectExec(regexp.QuoteMeta("INSERT INTO ops.audit_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock2.ExpectCommit()
	s2 := fixedStore(t, db2)
	planExec, out, err := s2.RestoreCheckpoint(context.Background(), "task-1", "cp-1", "appr-1", 0, false, Actor{Type: "system", ID: "svc"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}

	for _, label := range []string{"kind", "from", "to", "allowed"} {
		switch label {
		case "kind":
			if planDry.Kind != planExec.Kind {
				t.Fatalf("dry-run kind %s != execute kind %s", planDry.Kind, planExec.Kind)
			}
		case "from":
			if planDry.From != planExec.From {
				t.Fatalf("dry-run from %s != execute from %s", planDry.From, planExec.From)
			}
		case "to":
			if planDry.To != planExec.To {
				t.Fatalf("dry-run to %s != execute to %s", planDry.To, planExec.To)
			}
		default:
			if planDry.Allowed != planExec.Allowed {
				t.Fatalf("dry-run allowed %v != execute allowed %v", planDry.Allowed, planExec.Allowed)
			}
		}
	}
	if planExec.Kind != PlanKindResume || planExec.To != StatePlanned || !planExec.Allowed {
		t.Fatalf("execute plan = %+v, want allowed resume -> planned", planExec)
	}
	if out.Status != StatePlanned || out.Version != 3 || out.BlockedReason != "" {
		t.Fatalf("resumed task = status %s version %d blocked_reason %q", out.Status, out.Version, out.BlockedReason)
	}
	if err := mock1.ExpectationsWereMet(); err != nil {
		t.Fatalf("dry-run expectations: %v", err)
	}
	if err := mock2.ExpectationsWereMet(); err != nil {
		t.Fatalf("execute expectations: %v", err)
	}
}

func TestResumeWithoutApproval(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cp := cpStateJSON(t, "planned", "cp title")
	expectTaskAndCheckpoint(mock, "blocked", 2, cp)
	mock.ExpectRollback()

	s := fixedStore(t, db)
	_, _, err = s.RestoreCheckpoint(context.Background(), "task-1", "cp-1", "", 0, false, Actor{Type: "system", ID: "svc"})
	if !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("err = %v, want ErrApprovalRequired", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestResumeRejectedApproval(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cp := cpStateJSON(t, "planned", "cp title")
	expectTaskAndCheckpoint(mock, "blocked", 2, cp)
	expectApproval(mock, "appr-1", "task-1", "restore", "rejected", "")
	mock.ExpectRollback()

	s := fixedStore(t, db)
	_, _, err = s.RestoreCheckpoint(context.Background(), "task-1", "cp-1", "appr-1", 0, false, Actor{Type: "system", ID: "svc"})
	if !errors.Is(err, ErrApprovalRejected) {
		t.Fatalf("err = %v, want ErrApprovalRejected", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// TestReopenExecute reopens a completed task as a new attempt: reviewer/lead
// approval, attempt+1, cancel fields cleared, task.reopened +
// task.checkpoint_restored events, and the double audit record.
func TestReopenExecute(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cp := cpStateJSON(t, "completed", "cp title")
	expectTaskAndCheckpoint(mock, "completed", 5, cp)
	expectApproval(mock, "appr-2", "task-1", "reopen", "approved", "human")
	expectPreRestoreSnapshot(mock)
	// 10 args for the reopen UPDATE (status + cancel_reason present).
	mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET")).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "task-1", int64(5)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	expectEventPair(mock, "task-1") // task.checkpoint_restored
	expectEventPair(mock, "task-1") // task.reopened
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO ops.audit_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO ops.audit_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	s := fixedStore(t, db)
	plan, out, err := s.ReopenTask(context.Background(), "task-1", "cp-1", "appr-2", "rework", 0, Actor{Type: "human", ID: "h-1"})
	if err != nil {
		t.Fatalf("ReopenTask: %v", err)
	}
	if plan.Kind != PlanKindReopen || plan.From != StateCompleted || plan.To != StatePlanned || !plan.Allowed {
		t.Fatalf("plan = %+v, want allowed reopen completed->planned", plan)
	}
	if out.Status != StatePlanned || out.Attempt != 2 || out.Version != 6 {
		t.Fatalf("reopened task = status %s attempt %d version %d, want planned 2 6", out.Status, out.Attempt, out.Version)
	}
	if !out.CancelledAt.IsZero() || out.CancelReason != "" || out.ReplacementTaskID != "" {
		t.Fatalf("cancel fields not cleared: %+v", out)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestReopenRequiresTerminalTask(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cp := cpStateJSON(t, "in_progress", "cp title")
	expectTaskAndCheckpoint(mock, "in_progress", 3, cp)
	mock.ExpectRollback()

	s := fixedStore(t, db)
	_, _, err = s.ReopenTask(context.Background(), "task-1", "cp-1", "appr-2", "", 0, Actor{Type: "human", ID: "h-1"})
	if !errors.Is(err, ErrStateConflict) {
		t.Fatalf("err = %v, want ErrStateConflict", err)
	}
	// regression: the not-terminal message must name the
	// TASK id, not the checkpoint id (field-swap bug printed checkpoint_id
	// = misleading diagnostic on LIVE).
	if !strings.Contains(err.Error(), "task-1") {
		t.Fatalf("error message missing task id: %q", err.Error())
	}
	if strings.Contains(err.Error(), "cp-1") {
		t.Fatalf("error message leaked checkpoint id: %q", err.Error())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestReopenApprovalGate(t *testing.T) {
	cases := []struct {
		name         string
		action       string
		status       string
		resolvedRole string
		want         error
	}{
		{"pending approval", "reopen", "pending", "", ErrApprovalRequired},
		{"rejected approval", "reopen", "rejected", "human", ErrApprovalRejected},
		{"wrong action", "restore", "approved", "human", ErrApprovalRequired},
		{"wrong subject", "reopen", "approved", "human", ErrApprovalRequired}, // subject mismatch below
		{"role below reviewer", "reopen", "approved", "worker", ErrApprovalRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			cp := cpStateJSON(t, "completed", "cp title")
			expectTaskAndCheckpoint(mock, "completed", 5, cp)
			subject := "task-1"
			if tc.name == "wrong subject" {
				subject = "other-task"
			}
			expectApproval(mock, "appr-2", subject, tc.action, tc.status, tc.resolvedRole)
			mock.ExpectRollback()

			s := fixedStore(t, db)
			_, _, err = s.ReopenTask(context.Background(), "task-1", "cp-1", "appr-2", "", 0, Actor{Type: "human", ID: "h-1"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("expectations: %v", err)
			}
		})
	}
}

func TestRestoreCASVersionConflict(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cp := cpStateJSON(t, "in_progress", "cp title")
	expectTaskAndCheckpoint(mock, "in_progress", 3, cp)
	expectPreRestoreSnapshot(mock)
	// The caller pinned version 99 in If-Match; the row is at 3, so the CAS
	// misses and nothing is written.
	mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET")).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "task-1", int64(99)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	s := fixedStore(t, db)
	_, _, err = s.RestoreCheckpoint(context.Background(), "task-1", "cp-1", "", 99, false, Actor{Type: "system", ID: "svc"})
	if !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("err = %v, want ErrVersionConflict", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}
