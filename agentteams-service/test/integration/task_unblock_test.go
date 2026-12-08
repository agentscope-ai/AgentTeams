//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/lease"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func mustTransitionAct(t *testing.T, s *task.Store, id string, action task.Action, o task.TransitionOpts) *task.Task {
	t.Helper()
	tk, err := s.Transition(context.Background(), id, action, task.Actor{Type: "human", ID: "h1"}, o)
	if err != nil {
		t.Fatalf("transition %s %s: %v", id, action, err)
	}
	return tk
}

func blockWithCondition(t *testing.T, s *task.Store, id, kind, refID, readyAt string) {
	t.Helper()
	mustTransitionAct(t, s, id, task.ActionStart, task.TransitionOpts{})
	mustTransitionAct(t, s, id, task.ActionSubmit, task.TransitionOpts{SubmissionID: "sub-" + id})
	mustTransitionAct(t, s, id, task.ActionBlock, task.TransitionOpts{Reason: "blocked", UnblockKind: kind, UnblockRef: refID, UnblockAt: readyAt})
}

func TestL1UnblockDependencyAndTime(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	now := base
	s.Now = func() time.Time { return now }
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	const team = "01ARZ3NDEKTSV4RRFFQ69G5FAA"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "l1", Name: "L1", OwnerScope: "team", OwnerTeamID: team}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatalf("project: %v", err)
	}
	if _, err := s.Create(ctx, &task.Task{ID: "dep1", ProjectUID: project, Title: "dep"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatalf("dep: %v", err)
	}
	mustTransitionAct(t, s, "dep1", task.ActionStart, task.TransitionOpts{})
	mustTransitionAct(t, s, "dep1", task.ActionSubmit, task.TransitionOpts{SubmissionID: "sub-dep"})
	mustTransitionAct(t, s, "dep1", task.ActionAccept, task.TransitionOpts{})
	if _, err := s.Create(ctx, &task.Task{ID: "b1", ProjectUID: project, Title: "b1"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatalf("b1: %v", err)
	}
	blockWithCondition(t, s, "b1", "dependency", "dep1", "")
	if _, err := s.Create(ctx, &task.Task{ID: "b2", ProjectUID: project, Title: "b2"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatalf("b2: %v", err)
	}
	future := base.Add(2 * time.Hour).Format(time.RFC3339)
	blockWithCondition(t, s, "b2", "time", "", future)
	ops := openOpsForScheduler(t)
	ls := &lease.Store{DB: ops, Now: func() time.Time { return now }}
	sc := task.NewScanner(s, ls)
	sc.Clock = func() time.Time { return now }
	sc.Holder = "scanner-1"
	stats, err := sc.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if stats.Unblocked != 1 {
		t.Fatalf("unblocked = %d, want 1", stats.Unblocked)
	}
	got, err := s.Get(ctx, "b1")
	if err != nil || got.Status != task.StatePlanned {
		t.Fatalf("b1 = %v %v", got, err)
	}
	if got, _ := s.Get(ctx, "b2"); got.Status != task.StateBlocked {
		t.Fatalf("b2 must stay blocked, got %v", got.Status)
	}
	if stats, err := sc.ScanOnce(ctx); err != nil || stats.Unblocked != 0 {
		t.Fatalf("second scan = %+v %v", stats, err)
	}
	now = base.Add(3 * time.Hour)
	if stats, err := sc.ScanOnce(ctx); err != nil || stats.Unblocked != 1 {
		t.Fatalf("time scan = %+v %v", stats, err)
	}
	if got, _ := s.Get(ctx, "b2"); got.Status != task.StatePlanned {
		t.Fatalf("b2 = %v", got.Status)
	}
}

func TestL1UnblockApproval(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	now := base
	s.Now = func() time.Time { return now }
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "l1a", Name: "L1A", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatalf("project: %v", err)
	}
	if _, err := s.Create(ctx, &task.Task{ID: "b3", ProjectUID: project, Title: "b3"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatalf("b3: %v", err)
	}
	appr, err := s.RequestTaskRestore(ctx, "b3", "h1")
	if err != nil {
		t.Fatalf("approval: %v", err)
	}
	blockWithCondition(t, s, "b3", "approval", appr.ApprovalID, "")
	ops := openOpsForScheduler(t)
	ls := &lease.Store{DB: ops, Now: func() time.Time { return now }}
	sc := task.NewScanner(s, ls)
	sc.Clock = func() time.Time { return now }
	sc.Holder = "scanner-2"
	if stats, err := sc.ScanOnce(ctx); err != nil || stats.Unblocked != 0 {
		t.Fatalf("pending approval scan = %+v %v", stats, err)
	}
	if _, err := s.DecideApproval(ctx, appr.ApprovalID, task.Actor{Type: "human", ID: "approver"}, "approved", "ok", 0); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if stats, err := sc.ScanOnce(ctx); err != nil || stats.Unblocked != 1 {
		t.Fatalf("approved scan = %+v %v", stats, err)
	}
}
