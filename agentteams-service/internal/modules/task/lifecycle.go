package task

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// A4 (13/30 section 6): lifecycle separation between task-bound loops and
// independent plans.
//
//   - task-bound loop (loops.task_id set): ends with its task and only ever
//     wakes that same task — it never creates execution tasks.
//   - independent plan (loops.task_id empty): every trigger creates one
//     execution task; the occurrence's task_id points at it and becomes
//     answered when that task reaches a terminal state.

// onTaskTerminal applies the lifecycle rules inside the transition
// transaction: a task entering completed/cancelled ends its task-bound loops
// and answers every occurrence bound to it as the execution task.
func (s *Store) onTaskTerminal(ctx context.Context, tx *sql.Tx, t *Task, now time.Time) error {
	if t.Status != StateCompleted && t.Status != StateCancelled {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE loops SET status = 'ended', version = version + 1, updated_at = ? WHERE task_id = ? AND status IN ('active','paused')", now, t.ID); err != nil {
		return fmt.Errorf("task: end task-bound loops: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE loop_occurrences SET status = 'answered', updated_at = ? WHERE task_id = ? AND status IN ('accepted','delivered')", now, t.ID); err != nil {
		return fmt.Errorf("task: answer bound occurrences: %w", err)
	}
	// Windows that never left the queue are skipped, not answered: an
	// execution task that never started cannot have answered anything.
	if _, err := tx.ExecContext(ctx, "UPDATE loop_occurrences SET status = 'skipped', updated_at = ? WHERE task_id = ? AND status IN ('pending','dispatching')", now, t.ID); err != nil {
		return fmt.Errorf("task: skip bound occurrences: %w", err)
	}
	return nil
}

// BindOccurrenceTask records the execution task an occurrence dispatched
// (13/30 section 6: occurrences.execution_task_id back-reference; the column
// is named task_id per section 5).
func (s *Store) BindOccurrenceTask(ctx context.Context, occurrenceID, taskID string, now time.Time) error {
	if _, err := s.DB.ExecContext(ctx, "UPDATE loop_occurrences SET task_id = ?, updated_at = ? WHERE id = ?", taskID, now, occurrenceID); err != nil {
		return fmt.Errorf("task: bind occurrence task: %w", err)
	}
	return nil
}

// CreateExecutionTaskForLoop creates the execution task for one independent
// plan trigger. The task inherits the plan's scope (team or principal) and
// records the plan's sender identity as creator.
func (s *Store) CreateExecutionTaskForLoop(ctx context.Context, l *Loop, occ *Occurrence, now time.Time) (*Task, error) {
	title := l.Name + " · " + occ.TriggerKind + " · " + occ.WindowStart.UTC().Format("2006-01-02T15:04:05Z")
	if len(title) > 500 {
		title = title[:500]
	}
	scopeType, scopeID := ScopeTeam, l.TeamUID
	if l.TeamUID == "" {
		scopeType, scopeID = ScopePrincipal, l.OwnerID
	}
	creatorType, creatorID := l.SenderType, l.SenderID
	if creatorType == "" {
		creatorType, creatorID = "system", "loop-scheduler"
	}
	t := &Task{
		ID:              NewID(),
		Title:           title,
		TaskKind:        TaskKindExecution,
		TeamID:          l.TeamUID,
		ProjectUID:      l.ProjectUID,
		ScopeType:       scopeType,
		ScopeID:         scopeID,
		CreatorType:     creatorType,
		CreatorID:       creatorID,
		Description:     l.Prompt,
		ExecutingTeamID: l.TeamUID,
	}
	return s.Create(ctx, t, Actor{Type: creatorType, ID: creatorID})
}
