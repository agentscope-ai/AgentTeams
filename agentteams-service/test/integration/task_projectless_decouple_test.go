//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// TestProjectlessTaskLifecycleDecouple pins #1808 A1 end to end at the
// Store level: a task with an empty ProjectUID (team scope, then principal
// scope) goes claim -> start -> submit -> accept -> complete without any
// project row, and projectTerminalGuardTx never fires on the empty UID.
func TestProjectlessTaskLifecycleDecouple(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	now := base
	s.Now = func() time.Time { return now }

	// Team scope: scope_id/team_id carry the dispatch team; no project row.
	created, err := s.Create(ctx, &task.Task{
		ID: "decouple-team-1", Title: "project-less team task",
		ScopeType: task.ScopeTeam, ScopeID: "team-decouple", TeamID: "team-decouple",
	}, task.Actor{Type: "leader", ID: "l1"})
	if err != nil {
		t.Fatalf("create team-scope project-less task: %v", err)
	}
	if created.ProjectUID != "" {
		t.Fatalf("ProjectUID = %q, want empty", created.ProjectUID)
	}
	if _, err := s.Claim(ctx, created.ID, "worker", "w1", 300*time.Second, 0, task.Actor{Type: "worker", ID: "w1"}); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := s.Transition(ctx, created.ID, task.ActionStart, task.Actor{Type: "worker", ID: "w1"}, task.TransitionOpts{}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := s.Transition(ctx, created.ID, task.ActionSubmit, task.Actor{Type: "worker", ID: "w1"}, task.TransitionOpts{SubmissionID: "sub-decouple-team"}); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if _, err := s.Transition(ctx, created.ID, task.ActionAccept, task.Actor{Type: "leader", ID: "l1"}, task.TransitionOpts{}); err != nil {
		t.Fatalf("accept: %v", err)
	}
	done, err := s.Transition(ctx, created.ID, task.ActionComplete, task.Actor{Type: "leader", ID: "l1"}, task.TransitionOpts{})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if done.Status != task.StateCompleted {
		t.Fatalf("status = %q, want completed", done.Status)
	}

	// Principal scope: a team-less caller task also completes with no project.
	created2, err := s.Create(ctx, &task.Task{
		ID: "decouple-prin-1", Title: "project-less principal task",
		ScopeType: task.ScopePrincipal, ScopeID: "h1",
	}, task.Actor{Type: "human", ID: "h1"})
	if err != nil {
		t.Fatalf("create principal-scope task: %v", err)
	}
	if created2.ProjectUID != "" || created2.ScopeType != task.ScopePrincipal {
		t.Fatalf("created2 = %+v, want empty project + principal scope", created2)
	}
	if _, err := s.Transition(ctx, created2.ID, task.ActionStart, task.Actor{Type: "human", ID: "h1"}, task.TransitionOpts{}); err != nil {
		t.Fatalf("principal start: %v", err)
	}
	if _, err := s.Transition(ctx, created2.ID, task.ActionSubmit, task.Actor{Type: "human", ID: "h1"}, task.TransitionOpts{SubmissionID: "sub-decouple-prin"}); err != nil {
		t.Fatalf("principal submit: %v", err)
	}
	if _, err := s.Transition(ctx, created2.ID, task.ActionAccept, task.Actor{Type: "human", ID: "h1"}, task.TransitionOpts{}); err != nil {
		t.Fatalf("principal accept: %v", err)
	}
	if _, err := s.Transition(ctx, created2.ID, task.ActionComplete, task.Actor{Type: "human", ID: "h1"}, task.TransitionOpts{}); err != nil {
		t.Fatalf("principal complete: %v", err)
	}
}
