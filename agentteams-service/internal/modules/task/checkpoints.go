package task

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

type checkpointState struct {
	Status        string `json:"status"`
	Title         string `json:"title"`
	Description   string `json:"description"`
	Priority      int    `json:"priority"`
	AssigneeType  string `json:"assignee_type"`
	AssigneeID    string `json:"assignee_id"`
	SubmissionID  string `json:"submission_id"`
	BlockedReason string `json:"blocked_reason"`
	Version       int64  `json:"version"`
}

// CheckpointDetail is one checkpoint plus its stored state.
type CheckpointDetail struct {
	CheckpointID string
	Seq          int64
	Kind         string
	Name         string
	StateHash    string
	State        json.RawMessage
	Pinned       bool
	CreatedAt    time.Time
}

// ErrCheckpointNotFound marks a missing checkpoint.
var ErrCheckpointNotFound = errors.New("task: checkpoint not found")

// PlanKind classifies what a checkpoint restore does (B13-1):
// field-only rollback, blocked->planned resume, terminal->planned reopen,
// or a plan that is blocked and cannot execute.
type PlanKind string

const (
	PlanKindFieldOnly PlanKind = "field_only"
	PlanKindResume    PlanKind = "resume"
	PlanKindReopen    PlanKind = "reopen"
	PlanKindBlocked   PlanKind = "blocked"
)

// ReopenRequiredRole is the role bucket a terminal reopen must be approved
// by. "reviewer" is the existing bucket covering human/manager/leader/
// team_leader (roleSatisfies), i.e. the design's "reviewer/lead" gate.
const ReopenRequiredRole = "reviewer"

// RestorePlan is the single plan shared by dry-run and execute of a
// checkpoint restore/reopen (B13-1). planRestore derives it purely from
// (task, checkpoint, actor); the store then evaluates the approval gate and
// writes the outcome back onto the plan, so both modes compute ToStatus
// through the same planner and can never disagree.
type RestorePlan struct {
	From             State          `json:"from_status"`
	To               State          `json:"to_status"`
	Kind             PlanKind       `json:"kind"`
	FieldChanges     map[string]any `json:"field_changes,omitempty"`
	Allowed          bool           `json:"allowed"`
	RequiredApproval bool           `json:"required_approval,omitempty"`
	RequiredRole     string         `json:"required_role,omitempty"`
	Blockers         []string       `json:"blockers,omitempty"`
}

// grant records a satisfied approval gate on the plan.
func (p *RestorePlan) grant() { p.Allowed = true; p.Blockers = nil }

// deny records a failed approval gate on the plan.
func (p *RestorePlan) deny(code string) { p.Allowed = false; p.Blockers = []string{code} }

// fieldChangesFrom diffs the restorable business fields (title,
// description, assignee, priority) between the live task and the checkpoint
// state. Status is never listed: the plan's Kind owns the status move.
func fieldChangesFrom(t *Task, cp checkpointState) map[string]any {
	changed := map[string]any{}
	if t.Title != cp.Title {
		changed["title"] = []any{t.Title, cp.Title}
	}
	if t.Description != cp.Description {
		changed["description"] = []any{t.Description, cp.Description}
	}
	if t.AssigneeType != cp.AssigneeType || t.AssigneeID != cp.AssigneeID {
		changed["assignee"] = []any{t.AssigneeType + ":" + t.AssigneeID, cp.AssigneeType + ":" + cp.AssigneeID}
	}
	if t.Priority != cp.Priority {
		changed["priority"] = []any{t.Priority, cp.Priority}
	}
	return changed
}

// planRestore is the pure planner shared by dry-run and execute (B13-1):
// any non-terminal state restores fields only (no status move, no
// approval); blocked resumes to planned under the existing restore
// approval gate; completed/cancelled/revision reopens to planned as a new
// attempt under a reviewer/lead approval gate. A checkpoint whose stored
// status is not a valid task state yields a blocked plan.
func planRestore(t *Task, cp checkpointState, a Actor) RestorePlan {
	changed := fieldChangesFrom(t, cp)
	from := t.Status
	if !ValidState(State(cp.Status)) {
		return RestorePlan{From: from, To: from, Kind: PlanKindBlocked, FieldChanges: changed, Allowed: false, Blockers: []string{"checkpoint_status_invalid"}}
	}
	switch {
	case !IsTerminal(from):
		// Field rollback: the status stays where it is.
		return RestorePlan{From: from, To: from, Kind: PlanKindFieldOnly, FieldChanges: changed, Allowed: true}
	case from == StateBlocked:
		// Resume: blocked -> planned, gated by the restore approval.
		return RestorePlan{From: from, To: StatePlanned, Kind: PlanKindResume, FieldChanges: changed, RequiredApproval: true, Blockers: []string{"approval_required"}}
	default:
		// Reopen: terminal -> planned as a new attempt, gated by a
		// reviewer/lead approval.
		return RestorePlan{From: from, To: StatePlanned, Kind: PlanKindReopen, FieldChanges: changed, RequiredApproval: true, RequiredRole: ReopenRequiredRole, Blockers: []string{"approval_required"}}
	}
}

func snapshotTask(t *Task) ([]byte, string) {
	st := checkpointState{
		Status: string(t.Status), Title: t.Title, Description: t.Description, Priority: t.Priority,
		AssigneeType: t.AssigneeType, AssigneeID: t.AssigneeID, SubmissionID: t.SubmissionID,
		BlockedReason: t.BlockedReason, Version: t.Version,
	}
	raw, _ := json.Marshal(st)
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func insertTaskOutbox(ctx context.Context, tx *sql.Tx, t *Task, kind string, payload map[string]any, now time.Time) error {
	if payload == nil {
		payload = map[string]any{}
	}
	payload["task_id"] = t.ID
	payload["status"] = string(t.Status)
	payload["version"] = t.Version
	return insertTaskOutboxRow(ctx, tx, t.ProjectUID, t.ID, kind, payload, now)
}

// insertTaskOutboxRow is the generic transaction-closure outbox writer (no
// task struct required, e.g. approval events).
func insertTaskOutboxRow(ctx context.Context, tx *sql.Tx, projectUID, taskID, kind string, payload map[string]any, now time.Time) error {
	if payload == nil {
		payload = map[string]any{}
	}
	raw, _ := json.Marshal(payload)
	var tid any
	if taskID != "" {
		tid = taskID
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_outbox (id, project_uid, task_id, event_kind, payload_json, status, attempts, available_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 'pending', 0, ?, ?, ?)`,
		NewID(), projectUID, tid, kind, string(raw), now, now, now); err != nil {
		return fmt.Errorf("task: insert outbox: %w", err)
	}
	return nil
}

func insertCheckpoint(ctx context.Context, tx *sql.Tx, t *Task, kind, name, restoreOf string, a Actor, now time.Time) (*CheckpointDetail, error) {
	var seq int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) + 1 FROM task_checkpoints WHERE task_id = ?", t.ID).Scan(&seq); err != nil {
		return nil, fmt.Errorf("task: next checkpoint seq: %w", err)
	}
	raw, hash := snapshotTask(t)
	id := NewID()
	var expires any
	if kind == "auto" {
		expires = now.Add(90 * 24 * time.Hour)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_checkpoints (checkpoint_id, project_uid, task_id, seq, kind, name, state_json, state_hash, restore_of_checkpoint_id, created_by_type, created_by_id, pinned, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		id, nullStr(t.ProjectUID), t.ID, seq, kind, nullStr(name), string(raw), hash, nullStr(restoreOf), nullStr(a.Type), nullStr(a.ID), expires, now); err != nil {
		return nil, fmt.Errorf("task: insert checkpoint: %w", err)
	}
	return &CheckpointDetail{CheckpointID: id, Seq: seq, Kind: kind, Name: name, StateHash: hash, State: raw, CreatedAt: now}, nil
}

// trimAutoCheckpoints keeps the newest 20 auto checkpoints per task.
func trimAutoCheckpoints(ctx context.Context, tx *sql.Tx, taskID string) error {
	rows, err := tx.QueryContext(ctx, "SELECT checkpoint_id FROM task_checkpoints WHERE task_id = ? AND kind = 'auto' AND pinned = 0 ORDER BY seq DESC", taskID)
	if err != nil {
		return fmt.Errorf("task: trim checkpoints: %w", err)
	}
	defer rows.Close()
	var keep, drop []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if len(keep) < 20 {
			keep = append(keep, id)
		} else {
			drop = append(drop, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range drop {
		if _, err := tx.ExecContext(ctx, "DELETE FROM task_checkpoints WHERE checkpoint_id = ?", id); err != nil {
			return fmt.Errorf("task: trim checkpoint %s: %w", id, err)
		}
	}
	return nil
}

// CreateCheckpoint snapshots the current task state (manual or imported).
func (s *Store) CreateCheckpoint(ctx context.Context, taskID, kind, name string, a Actor) (*CheckpointDetail, error) {
	if kind == "" {
		kind = "manual"
	}
	switch kind {
	case "auto", "manual", "pre_restore", "imported":
	default:
		return nil, invalidRequest("task: checkpoint kind must be auto|manual|pre_restore|imported")
	}
	now := s.now()
	var out *CheckpointDetail
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", taskID)
		t, err := scanTask(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		cp, err := insertCheckpoint(ctx, tx, t, kind, name, "", a, now)
		if err != nil {
			return err
		}
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.checkpoint_created", Action("checkpoint"), a, "", now); err != nil {
			return err
		}
		if err := auditRecord(ctx, tx, t, a, "task.checkpoint.create", now); err != nil {
			return err
		}
		out = cp
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetCheckpoint reads one checkpoint of a task.
func (s *Store) GetCheckpoint(ctx context.Context, taskID, checkpointID string) (*CheckpointDetail, error) {
	var cp CheckpointDetail
	var raw []byte
	err := s.DB.QueryRowContext(ctx, "SELECT checkpoint_id, seq, kind, COALESCE(name, ''), state_hash, state_json, pinned, created_at FROM task_checkpoints WHERE task_id = ? AND checkpoint_id = ?", taskID, checkpointID).
		Scan(&cp.CheckpointID, &cp.Seq, &cp.Kind, &cp.Name, &cp.StateHash, &raw, &cp.Pinned, &cp.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrCheckpointNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("task: get checkpoint: %w", err)
	}
	cp.State = raw
	return &cp, nil
}

// RestoreCheckpoint plans and applies a checkpoint restore (B13-1).
// Dry-run and execute share planRestore: the dry-run returns the plan the
// execute would consume (same ToStatus, same gate outcome). The target
// checkpoint is pinned on execute so GC cannot prune the rollback target.
// expectedVersion (If-Match) guards the CAS; 0 means trust the row lock.
func (s *Store) RestoreCheckpoint(ctx context.Context, taskID, checkpointID, approvalID string, expectedVersion int64, dryRun bool, a Actor) (*RestorePlan, *Task, error) {
	now := s.now()
	var plan *RestorePlan
	var out *Task
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, cpState, err := s.loadTaskAndCheckpointTx(ctx, tx, taskID, checkpointID)
		if err != nil {
			return err
		}
		p := planRestore(t, cpState, a)
		if err := s.evaluatePlanApproval(ctx, tx, taskID, &p, approvalID); err != nil {
			return err
		}
		plan = &p
		out = t
		if dryRun {
			return nil
		}
		if p.Kind == PlanKindBlocked {
			return stateConflict("task: checkpoint has an invalid status; nothing to restore")
		}
		if !p.Allowed {
			return planGateError(&p)
		}
		return s.applyRestorePlan(ctx, tx, t, taskID, checkpointID, cpState, &p, expectedVersion, "", a, now)
	})
	if err != nil {
		return nil, nil, err
	}
	return plan, out, nil
}

// ReopenTask reopens a terminal task (completed/cancelled/revision) as a
// new attempt from a checkpoint (latest when checkpointID is empty),
// requiring an approved "reopen" approval decided by a reviewer/lead
// (B13-1). It pins the target checkpoint, takes the pre_restore snapshot,
// moves the task to planned under the version CAS, and emits
// task.reopened + task.checkpoint_restored.
func (s *Store) ReopenTask(ctx context.Context, taskID, checkpointID, approvalID, reason string, expectedVersion int64, a Actor) (*RestorePlan, *Task, error) {
	now := s.now()
	var plan *RestorePlan
	var out *Task
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		t, err := s.lockTaskTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		cpid := checkpointID
		if cpid == "" {
			cpid, err = s.latestCheckpointIDTx(ctx, tx, taskID)
			if err != nil {
				return err
			}
		}
		cpState, err := s.checkpointStateTx(ctx, tx, taskID, cpid)
		if err != nil {
			return err
		}
		p := planRestore(t, cpState, a)
		if p.Kind != PlanKindReopen {
			return stateConflict(fmt.Sprintf("task: %s is not terminal (%s); reopen is only for completed/cancelled/revision tasks", taskID, t.Status))
		}
		if err := s.evaluatePlanApproval(ctx, tx, taskID, &p, approvalID); err != nil {
			return err
		}
		plan = &p
		out = t
		if !p.Allowed {
			return planGateError(&p)
		}
		return s.applyRestorePlan(ctx, tx, t, taskID, cpid, cpState, &p, expectedVersion, reason, a, now)
	})
	if err != nil {
		return nil, nil, err
	}
	return plan, out, nil
}

// loadTaskAndCheckpointTx locks the task row and decodes the checkpoint
// state. Shared by RestoreCheckpoint (execute and dry-run).
func (s *Store) loadTaskAndCheckpointTx(ctx context.Context, tx *sql.Tx, taskID, checkpointID string) (*Task, checkpointState, error) {
	t, err := s.lockTaskTx(ctx, tx, taskID)
	if err != nil {
		return nil, checkpointState{}, err
	}
	cpState, err := s.checkpointStateTx(ctx, tx, taskID, checkpointID)
	if err != nil {
		return nil, checkpointState{}, err
	}
	return t, cpState, nil
}

// lockTaskTx reads the task row under FOR UPDATE.
func (s *Store) lockTaskTx(ctx context.Context, tx *sql.Tx, taskID string) (*Task, error) {
	row := tx.QueryRowContext(ctx, "SELECT "+taskColumns+" FROM tasks WHERE id = ? FOR UPDATE", taskID)
	t, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

// checkpointStateTx decodes the checkpoint state for taskID+checkpointID.
func (s *Store) checkpointStateTx(ctx context.Context, tx *sql.Tx, taskID, checkpointID string) (checkpointState, error) {
	var raw []byte
	var cpState checkpointState
	err := tx.QueryRowContext(ctx, "SELECT state_json FROM task_checkpoints WHERE task_id = ? AND checkpoint_id = ?", taskID, checkpointID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return cpState, ErrCheckpointNotFound
	}
	if err != nil {
		return cpState, fmt.Errorf("task: restore read checkpoint: %w", err)
	}
	if err := json.Unmarshal(raw, &cpState); err != nil {
		return cpState, fmt.Errorf("task: restore decode checkpoint: %w", err)
	}
	return cpState, nil
}

// latestCheckpointIDTx returns the newest checkpoint id of the task.
func (s *Store) latestCheckpointIDTx(ctx context.Context, tx *sql.Tx, taskID string) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, "SELECT checkpoint_id FROM task_checkpoints WHERE task_id = ? ORDER BY seq DESC LIMIT 1", taskID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrCheckpointNotFound
	}
	if err != nil {
		return "", fmt.Errorf("task: latest checkpoint: %w", err)
	}
	return id, nil
}

// evaluatePlanApproval reads the approval row referenced by the plan and
// records the gate outcome back onto it. It is shared by dry-run and
// execute (both must see the same plan) and never mutates the approval row.
func (s *Store) evaluatePlanApproval(ctx context.Context, tx *sql.Tx, taskID string, p *RestorePlan, approvalID string) error {
	var err error
	switch p.Kind {
	case PlanKindResume:
		err = checkRestoreApproval(ctx, tx, taskID, approvalID)
	case PlanKindReopen:
		err = checkReopenApproval(ctx, tx, taskID, approvalID)
	default:
		return nil
	}
	switch {
	case err == nil:
		p.grant()
	case errors.Is(err, ErrApprovalRejected):
		p.deny("approval_rejected")
	case errors.Is(err, ErrApprovalRequired):
		p.deny("approval_required")
	default:
		return err
	}
	return nil
}

// planGateError turns a denied plan into the wire error: a rejected or
// expired approval conflicts; a missing or pending one requires approval
// first.
func planGateError(p *RestorePlan) error {
	if p.Allowed {
		return nil
	}
	for _, b := range p.Blockers {
		if b == "approval_rejected" {
			return ErrApprovalRejected
		}
	}
	return ErrApprovalRequired
}

// applyRestorePlan consumes an allowed plan: it pins the target checkpoint
// (GC protection), takes the pre_restore snapshot, applies the field
// changes and the status move under the version CAS, and writes the plan's
// events (task.checkpoint_restored always; task.resumed for a blocked
// resume; task.reopened for a terminal reopen).
func (s *Store) applyRestorePlan(ctx context.Context, tx *sql.Tx, t *Task, taskID, checkpointID string, cp checkpointState, plan *RestorePlan, expectedVersion int64, reason string, a Actor, now time.Time) error {
	// Keep the rollback target: GC prunes non-pinned checkpoints.
	if _, err := tx.ExecContext(ctx, "UPDATE task_checkpoints SET pinned = 1 WHERE task_id = ? AND checkpoint_id = ?", taskID, checkpointID); err != nil {
		return fmt.Errorf("task: pin checkpoint: %w", err)
	}
	if _, err := insertCheckpoint(ctx, tx, t, "pre_restore", "before restore", checkpointID, a, now); err != nil {
		return err
	}
	casVersion := t.Version
	if expectedVersion != 0 {
		casVersion = expectedVersion
	}
	var (
		res sql.Result
		err error
	)
	switch plan.Kind {
	case PlanKindFieldOnly:
		res, err = tx.ExecContext(ctx, `UPDATE tasks SET title = ?, description = ?, priority = ?, assignee_type = ?, assignee_id = ?, updated_at = ? WHERE id = ? AND version = ?`,
			cp.Title, nullStr(cp.Description), cp.Priority, nullStr(cp.AssigneeType), nullStr(cp.AssigneeID), now, taskID, casVersion)
	case PlanKindResume:
		res, err = tx.ExecContext(ctx, `UPDATE tasks SET title = ?, description = ?, priority = ?, assignee_type = ?, assignee_id = ?, status = ?, blocked_reason = NULL, version = version + 1, updated_at = ? WHERE id = ? AND version = ?`,
			cp.Title, nullStr(cp.Description), cp.Priority, nullStr(cp.AssigneeType), nullStr(cp.AssigneeID), string(plan.To), now, taskID, casVersion)
	default: // PlanKindReopen: a new attempt from a terminal state.
		res, err = tx.ExecContext(ctx, `UPDATE tasks SET title = ?, description = ?, priority = ?, assignee_type = ?, assignee_id = ?, status = ?, attempt = attempt + 1, blocked_reason = NULL, cancel_reason = ?, replacement_task_id = NULL, cancelled_at = NULL, version = version + 1, updated_at = ? WHERE id = ? AND version = ?`,
			cp.Title, nullStr(cp.Description), cp.Priority, nullStr(cp.AssigneeType), nullStr(cp.AssigneeID), string(plan.To), nullStr(reason), now, taskID, casVersion)
	}
	if err != nil {
		return fmt.Errorf("task: restore update: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrVersionConflict
	}

	before := t.Status
	t.Title, t.Description, t.Priority = cp.Title, cp.Description, cp.Priority
	t.AssigneeType, t.AssigneeID = cp.AssigneeType, cp.AssigneeID
	t.BlockedReason = ""
	t.Status = plan.To
	if plan.Kind == PlanKindReopen {
		t.Attempt++
		t.CancelReason, t.ReplacementTaskID = "", ""
		t.CancelledAt = time.Time{}
	}
	t.Version++
	t.UpdatedAt = now

	payload := map[string]any{"checkpoint_id": checkpointID, "from": string(before), "to": string(plan.To), "plan_kind": string(plan.Kind)}
	if reason != "" {
		payload["reason"] = reason
	}
	if err := insertEvent(ctx, tx, t, before, t.Status, "task.checkpoint_restored", ActionRestore, a, "", now); err != nil {
		return err
	}
	if err := insertTaskOutbox(ctx, tx, t, "task.checkpoint_restored", payload, now); err != nil {
		return err
	}
	switch plan.Kind {
	case PlanKindResume:
		if err := insertEvent(ctx, tx, t, before, t.Status, "task.resumed", ActionRestore, a, "", now); err != nil {
			return err
		}
		if err := insertTaskOutbox(ctx, tx, t, "task.resumed", payload, now); err != nil {
			return err
		}
	case PlanKindReopen:
		if err := insertEvent(ctx, tx, t, before, t.Status, "task.reopened", ActionReopen, a, "", now); err != nil {
			return err
		}
		if err := insertTaskOutbox(ctx, tx, t, "task.reopened", payload, now); err != nil {
			return err
		}
	}
	if err := auditRecord(ctx, tx, t, a, "task.checkpoint.restore", now); err != nil {
		return err
	}
	if plan.Kind == PlanKindReopen {
		if err := auditRecord(ctx, tx, t, a, "task.reopen", now); err != nil {
			return err
		}
	}
	return nil
}
