package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// A1 (13/30 §3 + §12.2, upstream #1646 vocabulary): task kind and the access
// scope of project-less tasks.
const (
	TaskKindMain      = "main"
	TaskKindExecution = "execution"
)

const (
	ScopeTeam      = "team"
	ScopeAgent     = "agent"
	ScopePrincipal = "principal"
)

func validateTaskKind(kind string) error {
	switch kind {
	case "", TaskKindMain, TaskKindExecution:
		return nil
	default:
		return invalidRequest("task: invalid task_kind " + kind + " (want main|execution)")
	}
}

func validateScopeType(scope string) error {
	switch scope {
	case "", ScopeTeam, ScopeAgent, ScopePrincipal:
		return nil
	default:
		return invalidRequest("task: invalid scope_type " + scope + " (want team|agent|principal)")
	}
}

// validateMainTaskTx checks the main_task_id reference: it must exist, be a
// main task, and not be the task itself.
func validateMainTaskTx(ctx context.Context, tx *sql.Tx, taskID, mainID string) error {
	if mainID == taskID {
		return fmt.Errorf("%w: main_task_id equals the task id", ErrParentCycle)
	}
	var kind, status string
	err := tx.QueryRowContext(ctx, "SELECT COALESCE(task_kind,'main'), status FROM tasks WHERE id = ? FOR UPDATE", mainID).
		Scan(&kind, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: main task %s", ErrParentNotFound, mainID)
	}
	if err != nil {
		return err
	}
	if kind != TaskKindMain {
		return fmt.Errorf("%w: main task %s is not a main task", ErrParentNotFound, mainID)
	}
	return nil
}

// resolveScope fills the access-scope fields of a task from the caller's
// verified claims (never from the body, which would allow impersonation):
// a team caller scopes to its team, a team-less agent scopes to itself, and
// anything else (bare human / on-behalf) scopes to the principal.
// Project tasks keep their project ACL; the scope fields only carry the
// dispatch team (already set by the handler from the project owner team).
func resolveScope(t *Task, c Caller) {
	if t.ProjectUID != "" && !t.Standalone {
		if t.ScopeType == "" {
			t.ScopeType = ScopeTeam
		}
		if t.ScopeID == "" {
			t.ScopeID = t.TeamID
		}
		return
	}
	switch {
	case c.TeamUID != "":
		t.ScopeType = ScopeTeam
		if t.TeamID == "" {
			t.TeamID = c.TeamUID
		}
		t.ScopeID = t.TeamID
	case c.ActorType == "agent" || c.ActorType == "worker":
		t.ScopeType, t.ScopeID = ScopeAgent, c.ActorID
	default:
		// A team-less caller materializing a row for a named team (the
		// controller R1 task-state seam: system actor, no team claim)
		// scopes the row to that team so the team's workers can operate
		// on it; otherwise the row stays principal-scoped to the caller
		// .
		if t.TeamID != "" {
			t.ScopeType = ScopeTeam
			t.ScopeID = t.TeamID
			return
		}
		pid := c.OnBehalfOfID
		if pid == "" {
			pid = c.ActorID
		}
		t.ScopeType, t.ScopeID = ScopePrincipal, pid
	}
}
