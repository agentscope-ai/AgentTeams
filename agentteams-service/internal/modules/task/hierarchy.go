package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Hierarchy contract (upstream #1640): a Project holds main tasks and their
// subtasks. This file carries the service-side rules: a parent reference must
// exist in the same project and must not form a cycle; a coordinating parent
// (a task with subtasks) cannot be claimed/started by a Worker; and a parent
// cannot be accepted while any of its subtasks is unfinished.
var (
	// ErrParentNotFound marks a parent_task_id that does not exist in the
	// same project (unknown id, other project, legacy row).
	ErrParentNotFound = errors.New("task: parent task not found in the same project")
	// ErrParentCycle marks a parent reference that closes a cycle (self or
	// a longer ancestor loop).
	ErrParentCycle = errors.New("task: task parent cycle detected")
	// ErrCoordinatingParent marks a claim/start on a task that has subtasks.
	ErrCoordinatingParent = errors.New("task: coordinating parent task cannot be executed by a worker")
	// ErrUnfinishedSubtasks marks an accept while subtasks are unfinished.
	ErrUnfinishedSubtasks = errors.New("task: task has unfinished subtasks")
	// ErrParentTerminal marks a new subtask placed under a completed or
	// cancelled parent: a terminal parent can no longer accept children
	// (the upstream file-backed path does not validate this, so the kernel
	// contract is stricter; a completed parent cannot end up with an
	// unfinished child).
	ErrParentTerminal = errors.New("task: parent task is already completed or cancelled")
)

// maxParentDepth bounds the ancestor walk. The 1.2.8 contract is a flat
// main-task/subtask relation; the bound keeps a corrupt row tree from hanging
// the transaction.
const maxParentDepth = 64

// validateParentTx checks that parentID exists in the same project, is not the
// task itself, and does not introduce an ancestor cycle. Ancestor rows are
// locked FOR UPDATE so concurrent inserts on one chain serialise inside the
// caller's transaction.
func validateParentTx(ctx context.Context, tx *sql.Tx, taskID, projectUID, parentID string) error {
	current := strings.TrimSpace(parentID)
	if current == "" {
		return nil
	}
	visited := map[string]bool{taskID: true}
	for depth := 0; current != ""; depth++ {
		if depth >= maxParentDepth || visited[current] {
			return fmt.Errorf("%w: %s", ErrParentCycle, current)
		}
		visited[current] = true
		var project sql.NullString // A1: project-less (scope) tasks compare as ""
		var status string
		var next sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT project_uid, status, parent_task_id FROM tasks WHERE id = ? FOR UPDATE", current).Scan(&project, &status, &next)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrParentNotFound, current)
		}
		if err != nil {
			return err
		}
		if project.String != projectUID {
			return fmt.Errorf("%w: %s is in another project or scope", ErrParentNotFound, current)
		}
		if status == string(StateCompleted) || status == string(StateCancelled) {
			return fmt.Errorf("%w: %s is %s", ErrParentTerminal, current, status)
		}
		current = next.String
	}
	return nil
}

// childStatsTx returns (subtasks, unfinished subtasks) for taskID.
func childStatsTx(ctx context.Context, tx *sql.Tx, taskID string) (int, int, error) {
	var total, unfinished int
	err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*), COALESCE(SUM(CASE WHEN status <> 'completed' THEN 1 ELSE 0 END), 0) FROM tasks WHERE parent_task_id = ?",
		taskID).Scan(&total, &unfinished)
	return total, unfinished, err
}

// guardTaskTransitionTx applies the hierarchy rules for an action:
//   - start: refused for a coordinating parent (worker execution only targets
//     executable leaf tasks); a parent is submitted by its leader and accepted
//     once its subtasks are done;
//   - accept: refused while any subtask is unfinished (upstream #1640
//     "reject completing a parent with unfinished subtasks").
func guardTaskTransitionTx(ctx context.Context, tx *sql.Tx, t *Task, action Action) error {
	switch action {
	case ActionStart:
		total, _, err := childStatsTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		// A main task coordinates its execution children; starting the main
		// after dispatch is how it reaches in_progress. Only execution tasks
		// with nested subtasks are coordinating parents.
		if total > 0 && t.TaskKind != "main" {
			return fmt.Errorf("%w: %s has %d subtask(s)", ErrCoordinatingParent, t.ID, total)
		}
		// Project-level terminal fence: no task may start inside a project
		// whose lifecycle has settled (R249 #14㉜).
		return projectTerminalGuardTx(ctx, tx, t.ProjectUID)
	case ActionAccept:
		total, unfinished, err := childStatsTx(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		if total > 0 && unfinished > 0 {
			return fmt.Errorf("%w: %s has %d unfinished subtask(s)", ErrUnfinishedSubtasks, t.ID, unfinished)
		}
		// Checklist service-policy gate (P2 checklist A+): an existing checklist
		// with unfinished entries refuses accept; a task without a checklist is
		// unaffected.
		if t.ChecklistTotal > 0 && t.ChecklistDone < t.ChecklistTotal {
			return fmt.Errorf("%w: %s checklist %d/%d done", ErrChecklistIncomplete, t.ID, t.ChecklistDone, t.ChecklistTotal)
		}
	}
	return nil
}
