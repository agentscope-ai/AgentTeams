//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// A4 integration gate (13/30 section 6): task-bound loops end with their
// task, task-bound loops never replay a wake for a terminal task, independent
// plans create one execution task per trigger, and the idle watchdog
// escalates a stalled team.
func TestLoopLifecycleTaskBoundA4(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 11, 17, 14, 0, 0, 0, time.UTC)
	now := base
	s.Now = func() time.Time { return now }
	const team = "team-life"

	// 1. a task-bound loop ends with its task and skips pending windows.
	tk, err := s.Create(ctx, &task.Task{ID: "task-bound-1", Title: "bound", TeamID: team, ScopeType: "team", ScopeID: team}, task.Actor{Type: "system", ID: "admin"})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	l, err := s.CreateLoop(ctx, &task.Loop{TeamUID: team, Name: "loop-bound", TaskID: tk.ID, TargetKind: "task", TargetID: tk.ID}, task.Actor{Type: "system", ID: "admin"})
	if err != nil {
		t.Fatalf("create bound loop: %v", err)
	}
	occ, _, err := s.CreateOccurrence(ctx, l.ID, "manual", now, now, "pending", now)
	if err != nil {
		t.Fatalf("occurrence: %v", err)
	}
	if _, err := s.Transition(ctx, tk.ID, task.ActionCancel, task.Actor{Type: "system", ID: "admin"}, task.TransitionOpts{Reason: "done"}); err != nil {
		t.Fatalf("cancel task: %v", err)
	}
	loop, err := s.GetLoop(ctx, l.ID)
	if err != nil {
		t.Fatalf("loop read: %v", err)
	}
	if loop.Status != "ended" {
		t.Fatalf("bound loop status = %q, want ended", loop.Status)
	}
	oc, err := s.GetOccurrence(ctx, occ.ID)
	if err != nil {
		t.Fatalf("occurrence read: %v", err)
	}
	if oc.Status != "skipped" {
		t.Fatalf("pending occurrence = %q, want skipped", oc.Status)
	}

	// 2. the scheduler ends a bound loop whose task is already terminal and
	// never dispatches a wake for it.
	dead, err := s.Create(ctx, &task.Task{ID: "task-dead-1", Title: "dead", TeamID: team, ScopeType: "team", ScopeID: team}, task.Actor{Type: "system", ID: "admin"})
	if err != nil {
		t.Fatalf("create dead task: %v", err)
	}
	if _, err := s.Transition(ctx, dead.ID, task.ActionCancel, task.Actor{Type: "system", ID: "admin"}, task.TransitionOpts{Reason: "gone"}); err != nil {
		t.Fatalf("cancel dead task: %v", err)
	}
	deadLoop, err := s.CreateLoop(ctx, &task.Loop{TeamUID: team, Name: "loop-dead", TaskID: dead.ID, Trigger: []byte(`{"kind":"interval","seconds":60}`), MaxIterations: 5, MinIntervalSec: 60}, task.Actor{Type: "system", ID: "admin"})
	if err != nil {
		t.Fatalf("create dead loop: %v", err)
	}
	now = now.Add(61 * time.Second)
	sched := task.NewScheduler(s, nil)
	sched.Clock = func() time.Time { return now }
	if stats, err := sched.Tick(ctx); err != nil || stats.Dispatched != 0 {
		t.Fatalf("terminal-bound tick = %+v %v, want 0 dispatched", stats, err)
	}
	deadLoop, err = s.GetLoop(ctx, deadLoop.ID)
	if err != nil {
		t.Fatalf("dead loop read: %v", err)
	}
	if deadLoop.Status != "ended" {
		t.Fatalf("terminal-bound loop = %q, want ended", deadLoop.Status)
	}
	var kicks int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_outbox WHERE event_kind = 'loop.kick' AND task_id = ?", dead.ID).Scan(&kicks); err != nil {
		t.Fatalf("count kicks: %v", err)
	}
	if kicks != 0 {
		t.Fatalf("terminal-bound loop produced %d kicks, want 0", kicks)
	}
}

func TestLoopExecutionTaskA4(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	now := time.Date(2026, 11, 17, 14, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	const team = "team-exec"

	l, err := s.CreateLoop(ctx, &task.Loop{TeamUID: team, Name: "plan-exec", TaskID: ""}, task.Actor{Type: "system", ID: "admin"})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	occ, _, err := s.CreateOccurrence(ctx, l.ID, "manual", now, now, "pending", now)
	if err != nil {
		t.Fatalf("occurrence: %v", err)
	}
	sched := task.NewScheduler(s, nil)
	sched.Clock = func() time.Time { return now }
	if stats, err := sched.Tick(ctx); err != nil || stats.Dispatched != 1 {
		t.Fatalf("tick = %+v %v, want 1 dispatched", stats, err)
	}
	oc, err := s.GetOccurrence(ctx, occ.ID)
	if err != nil {
		t.Fatalf("occurrence read: %v", err)
	}
	if oc.Status != "accepted" {
		t.Fatalf("occurrence = %q, want accepted", oc.Status)
	}
	if oc.TaskID == "" {
		t.Fatal("independent plan occurrence must back-reference the execution task")
	}
	execTask, err := s.Get(ctx, oc.TaskID)
	if err != nil {
		t.Fatalf("execution task read: %v", err)
	}
	if execTask.TaskKind != task.TaskKindExecution {
		t.Fatalf("execution task kind = %q, want execution", execTask.TaskKind)
	}
	if execTask.TeamID != team {
		t.Fatalf("execution task team = %q, want %q", execTask.TeamID, team)
	}
	// The loop.trigger dispatch segment points at the execution task.
	var payload string
	if err := s.DB.QueryRowContext(ctx, "SELECT payload_json FROM task_outbox WHERE event_kind = 'loop.trigger' AND task_id = ?", oc.TaskID).Scan(&payload); err != nil {
		t.Fatalf("loop.trigger row: %v", err)
	}
	if !contains(payload, oc.TaskID) {
		t.Fatalf("loop.trigger payload %s missing execution task %s", payload, oc.TaskID)
	}
	// Completing the execution task answers the occurrence (13/30 section 6).
	if _, err := s.Transition(ctx, oc.TaskID, task.ActionCancel, task.Actor{Type: "system", ID: "admin"}, task.TransitionOpts{Reason: "exec done"}); err != nil {
		t.Fatalf("cancel exec task: %v", err)
	}
	oc, err = s.GetOccurrence(ctx, occ.ID)
	if err != nil {
		t.Fatalf("occurrence re-read: %v", err)
	}
	if oc.Status != "answered" {
		t.Fatalf("occurrence after execution terminal = %q, want answered", oc.Status)
	}
	// A task-bound loop with a live task creates no execution task.
	tk, err := s.Create(ctx, &task.Task{ID: "task-live-1", Title: "live", TeamID: team, ScopeType: "team", ScopeID: team}, task.Actor{Type: "system", ID: "admin"})
	if err != nil {
		t.Fatalf("create live task: %v", err)
	}
	bound, err := s.CreateLoop(ctx, &task.Loop{TeamUID: team, Name: "loop-live", TaskID: tk.ID}, task.Actor{Type: "system", ID: "admin"})
	if err != nil {
		t.Fatalf("create live bound loop: %v", err)
	}
	occ2, _, err := s.CreateOccurrence(ctx, bound.ID, "manual", now, now, "pending", now)
	if err != nil {
		t.Fatalf("bound occurrence: %v", err)
	}
	var before int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks").Scan(&before); err != nil {
		t.Fatalf("count tasks: %v", err)
	}
	if stats, err := sched.Tick(ctx); err != nil || stats.Dispatched != 1 {
		t.Fatalf("bound tick = %+v %v", stats, err)
	}
	var after int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks").Scan(&after); err != nil {
		t.Fatalf("count tasks: %v", err)
	}
	if after != before {
		t.Fatalf("task-bound loop created execution tasks: %d -> %d", before, after)
	}
	occ2, err = s.GetOccurrence(ctx, occ2.ID)
	if err != nil {
		t.Fatalf("bound occurrence read: %v", err)
	}
	if occ2.TaskID != tk.ID {
		t.Fatalf("bound occurrence task = %q, want %q", occ2.TaskID, tk.ID)
	}
}

func TestTeamIdleWatchdogA4(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 11, 17, 14, 0, 0, 0, time.UTC)
	now := base
	s.Now = func() time.Time { return now }
	const team = "team-idle"
	if _, err := s.CreateLoop(ctx, &task.Loop{TeamUID: team, Name: "plan-idle"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatalf("create loop: %v", err)
	}
	sc := task.NewScanner(s, nil)
	sc.Clock = func() time.Time { return now }
	sc.IdleQuiet = time.Second
	sc.IdleWindow = 600 * time.Second
	sc.IdleEscalateAfter = 3
	if _, err := sc.ScanOnce(ctx); err != nil {
		t.Fatalf("first scan: %v", err)
	}
	st, err := s.GetTeamIdle(ctx, team)
	if err != nil {
		t.Fatalf("idle read: %v", err)
	}
	if st.IdleSince.IsZero() {
		t.Fatal("idle team must record idle_since")
	}
	// Two windows: no escalation yet.
	now = base.Add(1300 * time.Second)
	if _, err := sc.ScanOnce(ctx); err != nil {
		t.Fatalf("second scan: %v", err)
	}
	var stalls int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_outbox WHERE event_kind = 'team.idle_stalled'").Scan(&stalls); err != nil {
		t.Fatalf("count stalls: %v", err)
	}
	if stalls != 0 {
		t.Fatalf("escalated early: %d", stalls)
	}
	// Third window: one escalation.
	now = base.Add(1900 * time.Second)
	if _, err := sc.ScanOnce(ctx); err != nil {
		t.Fatalf("third scan: %v", err)
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_outbox WHERE event_kind = 'team.idle_stalled'").Scan(&stalls); err != nil {
		t.Fatalf("count stalls: %v", err)
	}
	if stalls != 1 {
		t.Fatalf("stalls = %d, want 1", stalls)
	}
	st, err = s.GetTeamIdle(ctx, team)
	if err != nil {
		t.Fatalf("idle read: %v", err)
	}
	if st.EscalatedCount != 1 || st.EscalatedAt.IsZero() {
		t.Fatalf("escalation state = %+v", st)
	}
	// A non-terminal task on the board clears the idle epoch.
	if _, err := s.Create(ctx, &task.Task{ID: "task-busy-1", Title: "busy", TeamID: team, ScopeType: "team", ScopeID: team}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatalf("create busy task: %v", err)
	}
	now = now.Add(30 * time.Second)
	if _, err := sc.ScanOnce(ctx); err != nil {
		t.Fatalf("busy scan: %v", err)
	}
	st, err = s.GetTeamIdle(ctx, team)
	if err != nil {
		t.Fatalf("idle read: %v", err)
	}
	if !st.IdleSince.IsZero() || st.StalledWindows != 0 || st.EscalatedCount != 0 {
		t.Fatalf("busy board must clear the idle epoch, got %+v", st)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
