package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// UnblockCondition is the L1 conditional auto-unblock row (59 §8.5).
type UnblockCondition struct {
	TaskID      string
	Kind        string // dependency|approval|attention|time
	RefID       string
	ReadyAt     time.Time
	SatisfiedAt time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

var (
	// ErrConditionNotMet marks an unmet unblock condition.
	ErrConditionNotMet = errors.New("task: unblock condition not met")
	// ErrNotBlocked marks an unblock on a non-blocked task.
	ErrNotBlocked = errors.New("task: task is not blocked")
	// ErrConditionNotFound marks a missing unblock condition.
	ErrConditionNotFound = errors.New("task: unblock condition not found")
)

const unblockColumns = "task_id, kind, COALESCE(ref_id,''), ready_at, satisfied_at, created_at, updated_at"

func upsertUnblockConditionTx(ctx context.Context, tx *sql.Tx, taskID, kind, refID string, readyAt, now time.Time) error {
	switch kind {
	case "dependency", "approval", "attention", "time":
	default:
		return invalidRequest("task: unblock kind must be dependency|approval|attention|time")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_unblock_conditions (task_id, kind, ref_id, ready_at, satisfied_at, created_at, updated_at) VALUES (?, ?, ?, ?, NULL, ?, ?) ON DUPLICATE KEY UPDATE kind = VALUES(kind), ref_id = VALUES(ref_id), ready_at = VALUES(ready_at), satisfied_at = NULL, updated_at = VALUES(updated_at)`,
		taskID, kind, nullStr(refID), nullTime(readyAt), now, now); err != nil {
		return fmt.Errorf("task: upsert unblock condition: %w", err)
	}
	return nil
}

// GetUnblockCondition reads the condition of a task.
func (s *Store) GetUnblockCondition(ctx context.Context, taskID string) (*UnblockCondition, error) {
	var c UnblockCondition
	var ra, sa sql.NullTime
	err := s.DB.QueryRowContext(ctx, "SELECT "+unblockColumns+" FROM task_unblock_conditions WHERE task_id = ?", taskID).
		Scan(&c.TaskID, &c.Kind, &c.RefID, &ra, &sa, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrConditionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("task: get unblock condition: %w", err)
	}
	if ra.Valid {
		c.ReadyAt = ra.Time
	}
	if sa.Valid {
		c.SatisfiedAt = sa.Time
	}
	return &c, nil
}

// ErrConditionNotManual marks a manual satisfy attempt on a condition kind
// that resolves automatically (dependency/approval/time).
var ErrConditionNotManual = errors.New("task: only attention conditions can be satisfied manually")

// SatisfyUnblockCondition marks an attention condition resolved by a human.
func (s *Store) SatisfyUnblockCondition(ctx context.Context, taskID string) error {
	now := s.now()
	res, err := s.DB.ExecContext(ctx, "UPDATE task_unblock_conditions SET satisfied_at = ?, updated_at = ? WHERE task_id = ? AND satisfied_at IS NULL", now, now, taskID)
	if err != nil {
		return fmt.Errorf("task: satisfy unblock condition: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConditionNotFound
	}
	return nil
}

func conditionMetTx(ctx context.Context, tx *sql.Tx, c *UnblockCondition, now time.Time) (bool, error) {
	if !c.SatisfiedAt.IsZero() {
		return true, nil
	}
	switch c.Kind {
	case "dependency":
		if c.RefID == "" {
			return false, nil
		}
		var status string
		err := tx.QueryRowContext(ctx, "SELECT status FROM tasks WHERE id = ?", c.RefID).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return status == string(StateCompleted), nil
	case "approval":
		if c.RefID == "" {
			return false, nil
		}
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM approvals WHERE approval_id = ? AND status = 'approved'", c.RefID).Scan(&n); err != nil {
			return false, err
		}
		return n == 1, nil
	case "time":
		return !c.ReadyAt.IsZero() && !c.ReadyAt.After(now), nil
	case "attention":
		return false, nil
	default:
		return false, nil
	}
}

// UnblockTask applies the L1 blocked -> planned transition when the
// condition is met. It is the system-only path; normal Apply never allows
// a blocked state to leave.
func (s *Store) UnblockTask(ctx context.Context, taskID string, a Actor) (*Task, error) {
	now := s.now()
	var out *Task
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", taskID)
		t, err := scanTask(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if t.Status != StateBlocked {
			return ErrNotBlocked
		}
		var c UnblockCondition
		var ra, sa sql.NullTime
		err = tx.QueryRowContext(ctx, "SELECT "+unblockColumns+" FROM task_unblock_conditions WHERE task_id = ?", taskID).
			Scan(&c.TaskID, &c.Kind, &c.RefID, &ra, &sa, &c.CreatedAt, &c.UpdatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConditionNotFound
		}
		if err != nil {
			return err
		}
		if ra.Valid {
			c.ReadyAt = ra.Time
		}
		if sa.Valid {
			c.SatisfiedAt = sa.Time
		}
		met, err := conditionMetTx(ctx, tx, &c, now)
		if err != nil {
			return err
		}
		if !met {
			return ErrConditionNotMet
		}
		res, err := tx.ExecContext(ctx, "UPDATE tasks SET status = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?", string(StatePlanned), now, taskID, t.Version)
		if err != nil {
			return fmt.Errorf("task: unblock update: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrVersionConflict
		}
		before := t.Status
		t.Status = StatePlanned
		t.Version++
		t.UpdatedAt = now
		if err := insertEvent(ctx, tx, t, before, t.Status, "task.unblocked", Action("unlock"), a, "", now); err != nil {
			return err
		}
		if err := auditRecord(ctx, tx, t, a, "task.unblock", now); err != nil {
			return err
		}
		if err := insertTaskOutbox(ctx, tx, t, "task.unblocked", map[string]any{"condition": c.Kind, "ref_id": c.RefID}, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE task_unblock_conditions SET satisfied_at = ?, updated_at = ? WHERE task_id = ?", now, now, taskID); err != nil {
			return fmt.Errorf("task: mark condition satisfied: %w", err)
		}
		out = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// insertConditionOnBlock is called inside Transition for the block action.
func insertConditionOnBlock(ctx context.Context, tx *sql.Tx, t *Task, o TransitionOpts, now time.Time) error {
	if o.UnblockKind == "" {
		return nil
	}
	var readyAt time.Time
	if o.UnblockAt != "" {
		if ts, err := time.Parse(time.RFC3339, o.UnblockAt); err == nil {
			readyAt = ts.UTC()
		}
	}
	return upsertUnblockConditionTx(ctx, tx, t.ID, o.UnblockKind, o.UnblockRef, readyAt, now)
}

// conditionPayload is used by the scanner for audit/log payloads.
func conditionPayload(c *UnblockCondition) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"kind": c.Kind, "ref_id": c.RefID})
	return b
}
