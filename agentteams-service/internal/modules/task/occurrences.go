package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/audit"
)

// Occurrence is one trigger window of a loop (work.loop_occurrences).
type Occurrence struct {
	ID          string
	LoopID      string
	TriggerKind string
	WindowStart time.Time
	WindowEnd   time.Time
	Status      string
	Attempt     int
	LeaseUntil  time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
	// A3 (13/30 section 5): dispatch identity (copied from the loop) and the
	// accepted -> delivered -> answered state machine fields.
	TaskID      string
	SenderType  string
	SenderID    string
	RoomID      string
	OwnerType   string
	OwnerID     string
	DeliveredAt *time.Time
}

// ErrOccurrenceNotFound marks a missing occurrence.
var ErrOccurrenceNotFound = errors.New("task: occurrence not found")

// ErrIterationNotFound marks a missing iteration.
var ErrIterationNotFound = errors.New("task: iteration not found")

const occurrenceColumns = "id, loop_id, trigger_kind, window_start, window_end, status, attempt, lease_until, created_at, updated_at, COALESCE(task_id,''), COALESCE(sender_type,''), COALESCE(sender_id,''), COALESCE(room_id,''), COALESCE(owner_type,''), COALESCE(owner_id,''), delivered_at"

// CreateOccurrence inserts a window idempotently. created reports whether
// this call inserted the row (the unique (loop, kind, window_start) wins).
func (s *Store) CreateOccurrence(ctx context.Context, loopID, kind string, windowStart, windowEnd time.Time, status string, now time.Time) (*Occurrence, bool, error) {
	if loopID == "" || kind == "" {
		return nil, false, invalidRequest("task: occurrence loop_id and kind are required")
	}
	if status == "" {
		status = "pending"
	}
	id := NewID()
	var taskID, senderType, senderID, roomID, ownerType, ownerID string
	if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(task_id,''), COALESCE(sender_type,''), COALESCE(sender_id,''), COALESCE(target_room_id,''), COALESCE(owner_type,''), COALESCE(owner_id,'') FROM loops WHERE id = ?`, loopID).Scan(&taskID, &senderType, &senderID, &roomID, &ownerType, &ownerID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, ErrLoopNotFound
		}
		return nil, false, fmt.Errorf("task: create occurrence: %w", err)
	}
	res, err := s.DB.ExecContext(ctx, `INSERT IGNORE INTO loop_occurrences (id, loop_id, trigger_kind, window_start, window_end, status, attempt, created_at, updated_at, task_id, sender_type, sender_id, room_id, owner_type, owner_id) VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, loopID, kind, windowStart.UTC(), nullTime(windowEnd), status, now, now, nullStr(taskID), nullStr(senderType), nullStr(senderID), nullStr(roomID), nullStr(ownerType), nullStr(ownerID))
	if err != nil {
		return nil, false, fmt.Errorf("task: create occurrence: %w", err)
	}
	created := false
	if n, _ := res.RowsAffected(); n == 1 {
		created = true
	} else {
		// fetch the existing row
		var existingID string
		if err := s.DB.QueryRowContext(ctx, "SELECT id FROM loop_occurrences WHERE loop_id = ? AND trigger_kind = ? AND window_start = ?", loopID, kind, windowStart.UTC()).Scan(&existingID); err != nil {
			return nil, false, fmt.Errorf("task: find occurrence: %w", err)
		}
		id = existingID
	}
	o, err := s.GetOccurrence(ctx, id)
	if err != nil {
		return nil, false, err
	}
	return o, created, nil
}

// TriggerManualOccurrence creates the manual occurrence of
// POST /loops/{id}/trigger and its loop.trigger audit row in one
// transaction. The generic CreateOccurrence path (scheduler windows) stays
// audit-free: scheduled windows are not the manual trigger op.
func (s *Store) TriggerManualOccurrence(ctx context.Context, loop *Loop, a Actor, now time.Time) (*Occurrence, bool, error) {
	var occ *Occurrence
	var created bool
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		id := NewID()
		res, err := tx.ExecContext(ctx, `INSERT IGNORE INTO loop_occurrences (id, loop_id, trigger_kind, window_start, window_end, status, attempt, created_at, updated_at, task_id, sender_type, sender_id, room_id, owner_type, owner_id) VALUES (?, ?, 'manual', ?, ?, 'pending', 0, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, loop.ID, now.UTC(), now, now, now, nullStr(loop.TaskID), nullStr(loop.SenderType), nullStr(loop.SenderID), nullStr(loop.TargetRoomID), nullStr(loop.OwnerType), nullStr(loop.OwnerID))
		if err != nil {
			return fmt.Errorf("task: create occurrence: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			created = true
		} else {
			if err := tx.QueryRowContext(ctx, "SELECT id FROM loop_occurrences WHERE loop_id = ? AND trigger_kind = 'manual' AND window_start = ?", loop.ID, now.UTC()).Scan(&id); err != nil {
				return fmt.Errorf("task: find occurrence: %w", err)
			}
		}
		o, err := getOccurrenceTx(ctx, tx, id)
		if err != nil {
			return err
		}
		occ = o
		if !created {
			return nil // idempotent replay: no new row, no new audit row
		}
		v := loop.Version
		return auditRecordResource(ctx, tx, a, "loop.trigger", loop.ProjectUID, loop.TeamUID, &v, now)
	})
	if err != nil {
		return nil, false, err
	}
	return occ, created, nil
}

func getOccurrenceTx(ctx context.Context, tx *sql.Tx, id string) (*Occurrence, error) {
	o, err := scanOccurrence(tx.QueryRowContext(ctx, "SELECT "+occurrenceColumns+" FROM loop_occurrences WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOccurrenceNotFound
	}
	return o, err
}

// GetOccurrence reads one occurrence.
func (s *Store) GetOccurrence(ctx context.Context, id string) (*Occurrence, error) {
	row := s.DB.QueryRowContext(ctx, "SELECT "+occurrenceColumns+" FROM loop_occurrences WHERE id = ?", id)
	o, err := scanOccurrence(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOccurrenceNotFound
	}
	return o, err
}

// ListOccurrences lists occurrences of a loop, newest window first.
func (s *Store) ListOccurrences(ctx context.Context, loopID, status string, limit int) ([]*Occurrence, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := "SELECT " + occurrenceColumns + " FROM loop_occurrences WHERE loop_id = ?"
	args := []any{loopID}
	if status != "" {
		q += " AND status = ?"
		args = append(args, status)
	}
	q += " ORDER BY window_start DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("task: list occurrences: %w", err)
	}
	defer rows.Close()
	var out []*Occurrence
	for rows.Next() {
		o, err := scanOccurrence(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// MaxOccurrenceWindow returns the newest window_start for a loop, if any.
func (s *Store) MaxOccurrenceWindow(ctx context.Context, loopID string) (time.Time, bool, error) {
	var t sql.NullTime
	err := s.DB.QueryRowContext(ctx, "SELECT MAX(window_start) FROM loop_occurrences WHERE loop_id = ?", loopID).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("task: max occurrence window: %w", err)
	}
	if !t.Valid || t.Time.IsZero() {
		return time.Time{}, false, nil
	}
	return t.Time.UTC(), true, nil
}

// ClaimOccurrence moves a pending occurrence to dispatching with a lease.
func (s *Store) ClaimOccurrence(ctx context.Context, id, holderType, holderID string, ttl time.Duration, now time.Time) (bool, error) {
	res, err := s.DB.ExecContext(ctx, `UPDATE loop_occurrences SET status = 'dispatching', claimed_by_type = ?, claimed_by_id = ?, claimed_at = ?, lease_until = ?, attempt = attempt + 1, updated_at = ? WHERE id = ? AND status = 'pending'`,
		holderType, holderID, now, now.Add(ttl), now, id)
	if err != nil {
		return false, fmt.Errorf("task: claim occurrence: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SetLoopEnded ends a loop and skips its still-pending windows (A4 lifecycle:
// a task-bound loop ends with its terminal task, 13/30 section 6).
func (s *Store) SetLoopEnded(ctx context.Context, loopID string, now time.Time) error {
	if _, err := s.DB.ExecContext(ctx, "UPDATE loops SET status = 'ended', version = version + 1, updated_at = ? WHERE id = ? AND status <> 'ended'", now, loopID); err != nil {
		return fmt.Errorf("task: set loop ended: %w", err)
	}
	if _, err := s.DB.ExecContext(ctx, "UPDATE loop_occurrences SET status = 'skipped', updated_at = ? WHERE loop_id = ? AND status = 'pending'", now, loopID); err != nil {
		return fmt.Errorf("task: skip ended loop windows: %w", err)
	}
	return nil
}

// ErrOccurrenceTransition marks an occurrence state move the A3 machine
// (accepted -> delivered -> answered) does not allow.
var ErrOccurrenceTransition = errors.New("task: occurrence transition not allowed")

// ErrOccurrenceAnswerOpen marks an answered report whose execution task is
// still running: 13/30 section 5 requires answered to agree with the
// execution task's terminal state.
var ErrOccurrenceAnswerOpen = errors.New("task: occurrence answered while execution task is open")

// UpdateOccurrenceStatus drives the A3 three-state machine (13/30 section 5):
// accepted -> delivered -> answered. Acceptance is the outbox write success;
// delivered is the controller/manager delivery confirmation (delivered_at is
// backfilled); answered is the execution task reaching a terminal state.
// Acceptance is never completion.
func (s *Store) UpdateOccurrenceStatus(ctx context.Context, id, toStatus, taskID string, a Actor, now time.Time) (*Occurrence, error) {
	if toStatus != "delivered" && toStatus != "answered" {
		return nil, invalidRequest("task: occurrence status: must be delivered or answered")
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var curStatus, curTask string
		row := tx.QueryRowContext(ctx, "SELECT status, COALESCE(task_id,'') FROM loop_occurrences WHERE id = ? FOR UPDATE", id)
		if err := row.Scan(&curStatus, &curTask); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrOccurrenceNotFound
			}
			return fmt.Errorf("task: occurrence status read: %w", err)
		}
		switch {
		case toStatus == "delivered" && curStatus == "accepted":
		case toStatus == "answered" && (curStatus == "accepted" || curStatus == "delivered"):
		default:
			return fmt.Errorf("%w: %s -> %s", ErrOccurrenceTransition, curStatus, toStatus)
		}
		if toStatus == "answered" && taskID != "" {
			// 13/30 section 5 acceptance: answered must agree with the
			// execution task's terminal state. A task that is not in the
			// local store is a controller-side reference we cannot check.
			var taskStatus string
			err := tx.QueryRowContext(ctx, "SELECT status FROM tasks WHERE id = ?", taskID).Scan(&taskStatus)
			if err == nil && taskStatus != "completed" && taskStatus != "cancelled" {
				return fmt.Errorf("%w: task %s is %s", ErrOccurrenceAnswerOpen, taskID, taskStatus)
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("task: occurrence answer task lookup: %w", err)
			}
		}
		set := "UPDATE loop_occurrences SET status = ?, updated_at = ?"
		args := []any{toStatus, now}
		if toStatus == "delivered" {
			set += ", delivered_at = ?"
			args = append(args, now)
		}
		if toStatus == "answered" && taskID != "" {
			set += ", task_id = ?"
			args = append(args, taskID)
		}
		set += " WHERE id = ?"
		args = append(args, id)
		if _, err := tx.ExecContext(ctx, set, args...); err != nil {
			return fmt.Errorf("task: occurrence status update: %w", err)
		}
		var projectUID, teamUID string
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(l.project_uid,''), COALESCE(l.team_uid,'') FROM loop_occurrences o JOIN loops l ON l.id = o.loop_id WHERE o.id = ?", id).Scan(&projectUID, &teamUID); err != nil {
			return fmt.Errorf("task: occurrence audit attribution: %w", err)
		}
		e := audit.Event{
			RequestID: a.RequestID, ActorType: a.Type, ActorID: a.ID,
			OnBehalfOfType: a.OnBehalfOfType, OnBehalfOfID: a.OnBehalfOfID,
			TeamUID: teamUID, ProjectUID: projectUID, Action: "loop.occurrence_status", Decision: "allow",
			TokenJTI: a.TokenJTI, Client: a.Client,
		}
		if toStatus == "answered" && taskID != "" {
			e.TaskID = taskID
		}
		return audit.Record(ctx, tx, e, now)
	})
	if err != nil {
		return nil, err
	}
	return s.GetOccurrence(ctx, id)
}

// SetOccurrenceStatus updates an occurrence status.
func (s *Store) SetOccurrenceStatus(ctx context.Context, id, status string, now time.Time) error {
	if _, err := s.DB.ExecContext(ctx, "UPDATE loop_occurrences SET status = ?, updated_at = ? WHERE id = ?", status, now, id); err != nil {
		return fmt.Errorf("task: set occurrence status: %w", err)
	}
	return nil
}

// Iteration is one execution attempt of an occurrence (work.loop_iterations).
type Iteration struct {
	ID           string
	LoopID       string
	OccurrenceID string
	N            int64
	Status       string
	DispatchRef  string
	NextAction   string
	KickState    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

const iterationColumns = "id, loop_id, COALESCE(occurrence_id,''), n, status, COALESCE(dispatch_ref,''), COALESCE(next_action,''), COALESCE(kick_state,''), created_at, updated_at"

// NextIteration increments loops.current_iteration and inserts the iteration
// for occurrenceID. maxIterations <= 0 means unlimited.
func (s *Store) NextIteration(ctx context.Context, loopID, occurrenceID string, dispatchRef string, maxIterations int, now time.Time) (*Iteration, error) {
	var out *Iteration
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var cur int64
		if err := tx.QueryRowContext(ctx, "SELECT current_iteration FROM loops WHERE id = ? FOR UPDATE", loopID).Scan(&cur); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrLoopNotFound
			}
			return fmt.Errorf("task: next iteration read: %w", err)
		}
		if maxIterations > 0 && cur >= int64(maxIterations) {
			return ErrIterationLimit
		}
		n := cur + 1
		if _, err := tx.ExecContext(ctx, "UPDATE loops SET current_iteration = ?, version = version + 1, updated_at = ? WHERE id = ?", n, now, loopID); err != nil {
			return fmt.Errorf("task: next iteration update: %w", err)
		}
		id := NewID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO loop_iterations (id, loop_id, occurrence_id, n, status, dispatch_ref, created_at, updated_at) VALUES (?, ?, ?, ?, 'pending', ?, ?, ?)`,
			id, loopID, nullStr(occurrenceID), n, nullStr(dispatchRef), now, now); err != nil {
			return fmt.Errorf("task: insert iteration: %w", err)
		}
		out = &Iteration{ID: id, LoopID: loopID, OccurrenceID: occurrenceID, N: n, Status: "pending", DispatchRef: dispatchRef, CreatedAt: now, UpdatedAt: now}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ErrIterationLimit marks a loop that reached max_iterations.
var ErrIterationLimit = errors.New("task: loop reached max_iterations")

// ListIterations lists iterations of a loop, newest first.
func (s *Store) ListIterations(ctx context.Context, loopID string, limit int) ([]*Iteration, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT "+iterationColumns+" FROM loop_iterations WHERE loop_id = ? ORDER BY n DESC LIMIT ?", loopID, limit)
	if err != nil {
		return nil, fmt.Errorf("task: list iterations: %w", err)
	}
	defer rows.Close()
	var out []*Iteration
	for rows.Next() {
		var it Iteration
		if err := rows.Scan(&it.ID, &it.LoopID, &it.OccurrenceID, &it.N, &it.Status, &it.DispatchRef, &it.NextAction, &it.KickState, &it.CreatedAt, &it.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &it)
	}
	return out, rows.Err()
}

// validLoopScope reports whether the team/project combination is allowed by
// A2 (13/30 section 4.5): legacy (team+project), team-only, or independent
// plan (neither). Project without a team stays rejected.
func validLoopScope(l *Loop) bool {
	if l.ProjectUID != "" && l.TeamUID == "" {
		return false
	}
	return true
}

// CreateLoop inserts an active loop.
func (s *Store) CreateLoop(ctx context.Context, l *Loop, a Actor) (*Loop, error) {
	if l == nil || l.Name == "" {
		return nil, invalidRequest("task: loop create: name is required")
	}
	if !validLoopScope(l) {
		return nil, invalidRequest("task: loop create: project_uid requires team_uid")
	}
	if l.TargetKind != "" && l.TargetKind != "team" && l.TargetKind != "task" && l.TargetKind != "worker" {
		return nil, invalidRequest("task: loop create: target_kind must be team, task or worker")
	}
	if l.OwnerType != "" && l.OwnerType != "user" && l.OwnerType != "team" && l.OwnerType != "system" {
		return nil, invalidRequest("task: loop create: owner_type must be user, team or system")
	}
	if l.OwnerType == "" {
		// 13/30 section 4.2: the plan owner is its creator (transferable).
		// Humans own as user, the controller owns as system, and team
		// agents own as their team unless the caller set an explicit owner.
		switch {
		case a.Type == "human":
			l.OwnerType, l.OwnerID = "user", a.ID
		case a.Type == "system":
			l.OwnerType, l.OwnerID = "system", a.ID
		case l.TeamUID != "":
			l.OwnerType, l.OwnerID = "team", l.TeamUID
		default:
			l.OwnerType, l.OwnerID = "user", a.ID
		}
	}
	if len(l.Trigger) == 0 {
		l.Trigger = json.RawMessage(`{"kind":"manual"}`)
	}
	if l.ID == "" {
		l.ID = NewID()
	}
	if l.Status == "" {
		l.Status = "active"
	}
	if l.MaxIterations == 0 {
		l.MaxIterations = 10
	}
	if l.MinIntervalSec <= 0 {
		l.MinIntervalSec = 60
	}
	if l.MaxIntervalSec <= 0 {
		l.MaxIntervalSec = 3600
	}
	now := s.now()
	l.Version, l.CreatedAt, l.UpdatedAt = 1, now, now
	// the loop row lands with its workflow linkage in the
	// same transaction — instance = the project main instance, node = the
	// workflow_nodes node bound to the loop's task (task_id fallback).
	// A project without an instance yet leaves the link NULL (fail-open:
	// the loop row is the scheduling source of truth; the link fills on
	// the next lazy instance generation via the same node lookup is out of
	// scope, links at creation).
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO loops (id, team_uid, project_uid, name, goal, trigger_json, status, pause_sources_json, max_iterations, current_iteration, max_human_touch, human_touch_used, min_interval_seconds, max_interval_seconds, version, created_by_type, created_by_id, created_at, updated_at, task_id, owner_type, owner_id, target_kind, target_id, target_room_id, sender_type, sender_id, prompt) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, 0, ?, 0, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			l.ID, nullStr(l.TeamUID), nullStr(l.ProjectUID), l.Name, nullStr(l.Goal), string(l.Trigger), l.Status, l.MaxIterations, nullInt(l.MaxHumanTouch), l.MinIntervalSec, l.MaxIntervalSec, nullStr(a.Type), nullStr(a.ID), now, now, nullStr(l.TaskID), nullStr(l.OwnerType), nullStr(l.OwnerID), nullStr(l.TargetKind), nullStr(l.TargetID), nullStr(l.TargetRoomID), nullStr(l.SenderType), nullStr(l.SenderID), nullStr(l.Prompt)); err != nil {
			return fmt.Errorf("task: create loop: %w", err)
		}
		instanceID := ""
		if l.ProjectUID != "" {
			if err := tx.QueryRowContext(ctx, "SELECT instance_id FROM workflow_instances WHERE project_uid = ? AND scope = 'project' AND instance_key = 'default'", l.ProjectUID).Scan(&instanceID); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("task: create loop instance lookup: %w", err)
			}
		}
		nodeKey := ""
		if instanceID != "" && l.TaskID != "" {
			if err := tx.QueryRowContext(ctx, "SELECT node_key FROM workflow_nodes WHERE instance_id = ? AND task_id = ? LIMIT 1", instanceID, l.TaskID).Scan(&nodeKey); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("task: create loop node lookup: %w", err)
			}
		}
		if nodeKey == "" {
			nodeKey = l.TaskID
		}
		l.WorkflowInstanceID, l.WorkflowNodeKey = instanceID, nodeKey
		if _, err := tx.ExecContext(ctx, "UPDATE loops SET workflow_instance_id = ?, workflow_node_key = ? WHERE id = ?", nullStr(instanceID), nullStr(nodeKey), l.ID); err != nil {
			return fmt.Errorf("task: create loop workflow link: %w", err)
		}
		v := l.Version // 1, set at occurrences.go:373
		return auditRecordResource(ctx, tx, a, "loop.create", l.ProjectUID, l.TeamUID, &v, now)
	})
	if err != nil {
		return nil, err
	}
	return l, nil
}

// LoopAction pauses/resumes a loop with pause-source accumulation.
func (s *Store) LoopAction(ctx context.Context, loopID, action, source string, a Actor) (*Loop, error) {
	if source == "" {
		source = "user"
	}
	now := s.now()
	var out *Loop
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, "SELECT "+loopColumns+" FROM loops WHERE id = ? FOR UPDATE", loopID)
		l, err := scanLoop(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrLoopNotFound
		}
		if err != nil {
			return err
		}
		sources := l.PauseSources
		status := l.Status
		switch action {
		case "pause":
			status = "paused"
			found := false
			for _, x := range sources {
				if x == source {
					found = true
				}
			}
			if !found {
				sources = append(sources, source)
			}
		case "resume":
			next := make([]string, 0, len(sources))
			for _, x := range sources {
				if x != source {
					next = append(next, x)
				}
			}
			sources = next
			if len(sources) > 0 {
				status = "paused"
			} else {
				status = "active"
			}
		default:
			return invalidRequest("task: loop action must be pause|resume")
		}
		var raw any
		if len(sources) > 0 {
			enc, _ := json.Marshal(sources)
			raw = string(enc)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE loops SET status = ?, pause_sources_json = ?, version = version + 1, updated_at = ? WHERE id = ?", status, raw, now, loopID); err != nil {
			return fmt.Errorf("task: loop action: %w", err)
		}
		// R3-1: keep the project-meta loop.pause_sources contract observable
		// (the file-backed/legacy dispatch gate reads it) in the same
		// transaction as the authoritative work.loops row. A project without
		// a loop block is left untouched.
		if err := mirrorLoopPauseToProjectMeta(ctx, tx, l.ProjectUID, sources, source, action == "pause", now); err != nil {
			return err
		}
		l.Status, l.PauseSources, l.Version, l.UpdatedAt = status, sources, l.Version+1, now
		v := l.Version
		if err := audit.Record(ctx, tx, audit.Event{
			RequestID: a.RequestID, ActorType: a.Type, ActorID: a.ID,
			OnBehalfOfType: a.OnBehalfOfType, OnBehalfOfID: a.OnBehalfOfID,
			TeamUID: l.TeamUID, ProjectUID: l.ProjectUID, Action: "loop." + action,
			Decision: "allow", TokenJTI: a.TokenJTI, Client: a.Client, ResourceVersion: &v,
		}, now); err != nil {
			return fmt.Errorf("task: loop audit: %w", err)
		}
		out = l
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func scanOccurrence(r rowScanner) (*Occurrence, error) {
	var o Occurrence
	var we, lu, da sql.NullTime
	err := r.Scan(&o.ID, &o.LoopID, &o.TriggerKind, &o.WindowStart, &we, &o.Status, &o.Attempt, &lu, &o.CreatedAt, &o.UpdatedAt, &o.TaskID, &o.SenderType, &o.SenderID, &o.RoomID, &o.OwnerType, &o.OwnerID, &da)
	if err != nil {
		return nil, err
	}
	if we.Valid {
		o.WindowEnd = we.Time
	}
	if lu.Valid {
		o.LeaseUntil = lu.Time
	}
	if da.Valid {
		d := da.Time
		o.DeliveredAt = &d
	}
	return &o, nil
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func nullInt(n int) any {
	if n == 0 {
		return nil
	}
	return n
}
