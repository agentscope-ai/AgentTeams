//go:build integration

package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	klog "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/log"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func newTaskStore(t *testing.T) (*task.Store, *sql.DB) {
	t.Helper()
	resDSN, opsDSN := os.Getenv("AGENTTEAMS_TEST_RES_DSN"), os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if resDSN == "" || opsDSN == "" {
		t.Skip("integration: AGENTTEAMS_TEST_RES_DSN / AGENTTEAMS_TEST_OPS_DSN not set")
	}
	ctx := context.Background()
	lg, err := klog.New("error", io.Discard)
	if err != nil {
		t.Fatalf("logger: %v", err)
	}
	workDSN := os.Getenv("AGENTTEAMS_TEST_WORK_DSN")
	if workDSN == "" {
		cfg, err := gomysql.ParseDSN(opsDSN)
		if err != nil {
			t.Fatalf("parse ops dsn: %v", err)
		}
		cfg.DBName = "work"
		workDSN = cfg.FormatDSN()
	}
	// Integration databases are throwaway: recreate + migrate the work
	// schema ONCE per test binary (DDL is expensive on seekdb/OceanBase;
	// repeating it for every test previously pushed the suite past the
	// go test 10m timeout). Each test still gets a clean slate via the
	// table deletes below.
	taskSchemaOnce.Do(func() {
		res, err := db.Open(ctx, resDSN)
		if err != nil {
			taskSchemaErr = fmt.Errorf("open res: %w", err)
			return
		}
		defer res.Close()
		if _, err := res.ExecContext(ctx, "DROP DATABASE IF EXISTS work"); err != nil {
			taskSchemaErr = fmt.Errorf("drop work schema: %w", err)
			return
		}
		if _, err := res.ExecContext(ctx, "CREATE DATABASE work"); err != nil {
			taskSchemaErr = fmt.Errorf("create work schema: %w", err)
			return
		}
		if err := db.MigrateAll(ctx, resDSN, opsDSN, workDSN, "", "it-task", lg); err != nil {
			taskSchemaErr = fmt.Errorf("migrate: %w", err)
		}
	})
	if taskSchemaErr != nil {
		t.Fatalf("task schema setup: %v", taskSchemaErr)
	}
	work, err := db.Open(ctx, workDSN)
	if err != nil {
		t.Fatalf("open work: %v", err)
	}
	t.Cleanup(func() { work.Close() })
	cleanWorkTables(t, work)
	for _, stmt := range []string{
		"DELETE FROM ops.audit_events", "DELETE FROM ops.idempotency_keys",
		// Per-role background leases (taskforge:scheduler/scanner/notify) are
		// shared ops state; a leftover unexpired row would block the next
		// test's fake clock from acquiring it.
		"DELETE FROM ops.runtime_leases",
	} {
		if _, err := work.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("clean %q: %v", stmt, err)
		}
	}
	ops, err := db.Open(ctx, opsDSN)
	if err != nil {
		t.Fatalf("open ops: %v", err)
	}
	t.Cleanup(func() { ops.Close() })
	res, err := db.Open(ctx, resDSN)
	if err != nil {
		t.Fatalf("open res: %v", err)
	}
	t.Cleanup(func() { res.Close() })
	s := task.NewStore(work)
	s.Ops = ops
	s.Res = res
	if schema, err := db.SchemaOf(resDSN); err == nil {
		s.ResSchema = schema
	}
	s.Now = func() time.Time { return time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC) }
	return s, work
}

func mustTask(t *testing.T, s *task.Store, id string) *task.Task {
	t.Helper()
	tk, err := s.Create(context.Background(), &task.Task{ID: id, ProjectUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Title: "t-" + id, Priority: 3}, task.Actor{Type: "human", ID: "h1", RequestID: "req-1"})
	if err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
	return tk
}

func mustTransition(t *testing.T, s *task.Store, id string, action task.Action, o task.TransitionOpts) *task.Task {
	t.Helper()
	tk, err := s.Transition(context.Background(), id, action, task.Actor{Type: "worker", ID: "w1", RequestID: "req-2"}, o)
	if err != nil {
		t.Fatalf("transition %s %s: %v", id, action, err)
	}
	return tk
}

func countEvents(t *testing.T, s *task.Store, id string) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM task_events WHERE task_id = ?", id).Scan(&n); err != nil {
		t.Fatalf("count events: %v", err)
	}
	return n
}

func TestTaskStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	s, work := newTaskStore(t)

	tk := mustTask(t, s, "t1")
	if tk.Status != task.StatePlanned || tk.Version != 1 {
		t.Fatalf("created = %s v%d", tk.Status, tk.Version)
	}
	if got := countEvents(t, s, "t1"); got != 1 {
		t.Fatalf("events after create = %d", got)
	}
	got, err := s.Get(ctx, "t1")
	if err != nil || got.ID != "t1" {
		t.Fatalf("get: %v %v", got, err)
	}

	tk = mustTransition(t, s, "t1", task.ActionStart, task.TransitionOpts{ExpectedVersion: 1})
	if tk.Status != task.StateInProgress || tk.Version != 2 {
		t.Fatalf("start = %s v%d", tk.Status, tk.Version)
	}
	tk = mustTransition(t, s, "t1", task.ActionSubmit, task.TransitionOpts{ExpectedVersion: 2, SubmissionID: "sub-1"})
	if tk.Status != task.StateSubmitted || tk.SubmissionID != "sub-1" {
		t.Fatalf("submit = %s %q", tk.Status, tk.SubmissionID)
	}
	events := countEvents(t, s, "t1")
	tk2 := mustTransition(t, s, "t1", task.ActionSubmit, task.TransitionOpts{SubmissionID: "sub-1"})
	if tk2.Version != tk.Version || countEvents(t, s, "t1") != events {
		t.Fatalf("duplicate submit should be a no-op")
	}
	tk = mustTransition(t, s, "t1", task.ActionAccept, task.TransitionOpts{ExpectedVersion: 3})
	if tk.Status != task.StateCompleted || tk.Version != 4 {
		t.Fatalf("accept = %s v%d", tk.Status, tk.Version)
	}

	mustTask(t, s, "t2")
	if _, err := s.Transition(ctx, "t2", task.ActionStart, task.Actor{Type: "worker", ID: "w1"}, task.TransitionOpts{ExpectedVersion: 99}); !errors.Is(err, task.ErrVersionConflict) {
		t.Fatalf("stale version error = %v", err)
	}
	_, err = s.Transition(ctx, "t2", task.ActionAccept, task.Actor{Type: "worker", ID: "w1"}, task.TransitionOpts{})
	var te *task.TransitionError
	if !errors.As(err, &te) {
		t.Fatalf("invalid transition error = %v", err)
	}

	mustTask(t, s, "t3")
	mustTransition(t, s, "t3", task.ActionStart, task.TransitionOpts{})
	mustTransition(t, s, "t3", task.ActionSubmit, task.TransitionOpts{SubmissionID: "sub-3"})
	if _, err := s.Transition(ctx, "t3", task.ActionBlock, task.Actor{Type: "leader", ID: "l1"}, task.TransitionOpts{}); !errors.Is(err, task.ErrMissingReason) {
		t.Fatalf("block without reason = %v", err)
	}
	tk = mustTransition(t, s, "t3", task.ActionReject, task.TransitionOpts{Reason: "needs work"})
	if tk.Status != task.StateRevision {
		t.Fatalf("reject = %s", tk.Status)
	}

	if _, err := s.Transition(ctx, "t3", task.ActionRestore, task.Actor{Type: "admin", ID: "a1"}, task.TransitionOpts{}); !errors.Is(err, task.ErrApprovalRequired) {
		t.Fatalf("restore without approval = %v", err)
	}
	approvalID := task.NewID()
	if _, err := work.ExecContext(ctx, `INSERT INTO approvals (approval_id, subject_type, subject_id, action, requested_by_uid, status, version, created_at, decided_at) VALUES (?, 'task', 't3', 'restore', ?, 'approved', 1, ?, ?)`, approvalID, task.NewID(), time.Now().UTC(), time.Now().UTC()); err != nil {
		t.Fatalf("insert approval: %v", err)
	}
	tk = mustTransition(t, s, "t3", task.ActionRestore, task.TransitionOpts{ApprovalID: approvalID})
	if tk.Status != task.StatePlanned {
		t.Fatalf("restore = %s", tk.Status)
	}

	mustTask(t, s, "d1")
	mustTask(t, s, "d2")
	if _, err := work.ExecContext(ctx, "INSERT INTO task_dependencies (task_id, depends_on_task_id, state, updated_at) VALUES ('d2', 'd1', 'pending', ?)", time.Now().UTC()); err != nil {
		t.Fatalf("insert dependency: %v", err)
	}
	mustTransition(t, s, "d1", task.ActionStart, task.TransitionOpts{})
	mustTransition(t, s, "d1", task.ActionSubmit, task.TransitionOpts{SubmissionID: "sub-d1"})
	mustTransition(t, s, "d1", task.ActionAccept, task.TransitionOpts{})
	var depState string
	if err := work.QueryRowContext(ctx, "SELECT state FROM task_dependencies WHERE task_id = 'd2' AND depends_on_task_id = 'd1'").Scan(&depState); err != nil {
		t.Fatalf("read dependency: %v", err)
	}
	if depState != "satisfied" {
		t.Fatalf("dependency state = %q", depState)
	}

	var seqs []int64
	rows, err := work.QueryContext(ctx, "SELECT seq FROM task_events WHERE task_id = 't1' ORDER BY seq")
	if err != nil {
		t.Fatalf("read seqs: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan seq: %v", err)
		}
		seqs = append(seqs, v)
	}
	for i, v := range seqs {
		if v != int64(i+1) {
			t.Fatalf("seq[%d] = %d", i, v)
		}
	}
	var audits int
	if err := work.QueryRowContext(ctx, "SELECT COUNT(*) FROM ops.audit_events WHERE task_id = 't1'").Scan(&audits); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if audits == 0 {
		t.Fatalf("no audit rows for t1")
	}
}

func TestTaskStoreList(t *testing.T) {
	s, _ := newTaskStore(t)
	mustTask(t, s, "l1")
	mustTask(t, s, "l2")
	list, err := s.List(context.Background(), task.ListQuery{Status: task.StatePlanned})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("list = %d", len(list))
	}
}

var (
	taskSchemaOnce sync.Once
	taskSchemaErr  error
)

// cleanWorkTables deletes every row from the work schema's tables so a test
// starts from an empty database without paying the DDL+migration cost.
func cleanWorkTables(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	rows, err := db.QueryContext(ctx, "SELECT table_name FROM information_schema.tables WHERE table_schema = DATABASE()")
	if err != nil {
		t.Fatalf("list work tables: %v", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatalf("scan work table: %v", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close work tables: %v", err)
	}
	for _, name := range tables {
		if _, err := db.ExecContext(ctx, "DELETE FROM `"+name+"`"); err != nil {
			t.Fatalf("clean work table %s: %v", name, err)
		}
	}
}
