package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/lease"
)

// SchedulerStats summarises one scheduler tick.
type SchedulerStats struct {
	LeaseAcquired bool `json:"lease_acquired"`
	Loops         int  `json:"loops"`
	Created       int  `json:"created"`
	Skipped       int  `json:"skipped"`
	Dispatched    int  `json:"dispatched"`
}

// Scheduler is the task module's single-writer scheduler (T5). A tick
// creates occurrence windows from loop triggers, applies the admission
// gates, claims pending occurrences and emits one kick per iteration.
type Scheduler struct {
	Store *Store
	// Paused, when set and true, skips the tick (module upgrade window).
	Paused        func(ctx context.Context) bool
	Leases        *lease.Store
	Holder        string
	Clock         func() time.Time
	LeaseTTL      time.Duration
	Interval      time.Duration
	Grace         time.Duration
	MaxConcurrent int
	// MaxWindowsPerLoop caps the catch-up windows per tick (default 50).
	MaxWindowsPerLoop int
}

// NewScheduler returns a scheduler with defaults.
func NewScheduler(store *Store, leases *lease.Store) *Scheduler {
	return &Scheduler{Store: store, Leases: leases, Holder: "task-scheduler", LeaseTTL: 30 * time.Second, Interval: 10 * time.Second, Grace: 10 * time.Minute, MaxWindowsPerLoop: 50}
}

func (s *Scheduler) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

type triggerSpec struct {
	Kind         string
	Expr         string
	Seconds      int
	GraceSeconds int
	Misfire      string
}

func parseTrigger(raw []byte, fallbackInterval int) (triggerSpec, error) {
	var m map[string]any
	if len(raw) == 0 {
		return triggerSpec{Kind: "manual", GraceSeconds: 600, Misfire: "skip"}, nil
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return triggerSpec{}, fmt.Errorf("task: trigger json: %w", err)
	}
	spec := triggerSpec{Kind: "manual", GraceSeconds: 600, Misfire: "skip"}
	if v, ok := m["kind"].(string); ok && v != "" {
		spec.Kind = v
	}
	if v, ok := m["expr"].(string); ok {
		spec.Expr = v
	}
	if spec.Expr == "" {
		if v, ok := m["cron"].(string); ok {
			spec.Expr = v
		}
	}
	if v, ok := m["seconds"].(float64); ok && v > 0 {
		spec.Seconds = int(v)
	} else if v, ok := m["interval_seconds"].(float64); ok && v > 0 {
		spec.Seconds = int(v)
	} else if fallbackInterval > 0 {
		spec.Seconds = fallbackInterval
	}
	if v, ok := m["misfire_grace_seconds"].(float64); ok && v >= 0 {
		spec.GraceSeconds = int(v)
	}
	if v, ok := m["misfire"].(string); ok && v != "" {
		spec.Misfire = v
	}
	return spec, nil
}

// dueWindows returns the trigger windows in (after, now].
func (s *Scheduler) dueWindows(loop *Loop, spec triggerSpec, now time.Time) ([]time.Time, []time.Time, error) {
	last, hasLast, err := s.Store.MaxOccurrenceWindow(context.Background(), loop.ID)
	if err != nil {
		return nil, nil, err
	}
	if !hasLast {
		last = loop.CreatedAt.UTC()
	}
	switch spec.Kind {
	case "cron":
		if spec.Expr == "" {
			return nil, nil, invalidRequest("task: cron trigger without expr")
		}
		c, err := ParseCron(spec.Expr)
		if err != nil {
			return nil, nil, err
		}
		var starts, ends []time.Time
		next, ok := c.Next(last)
		for i := 0; ok && !next.After(now) && i < s.maxWindows(); i++ {
			starts = append(starts, next)
			ends = append(ends, next)
			next, ok = c.Next(next)
		}
		return starts, ends, nil
	case "interval":
		step := time.Duration(spec.Seconds) * time.Second
		if step < time.Second {
			step = time.Duration(loop.MinIntervalSec) * time.Second
		}
		if step <= 0 {
			return nil, nil, nil
		}
		anchor := loop.CreatedAt.UTC()
		if last.Before(anchor) {
			last = anchor
		}
		k := int64(last.Sub(anchor)/step) + 1
		var starts, ends []time.Time
		for i := 0; i < s.maxWindows(); i++ {
			w := anchor.Add(time.Duration(k) * step)
			if w.After(now) {
				break
			}
			starts = append(starts, w)
			ends = append(ends, w.Add(step))
			k++
		}
		return starts, ends, nil
	default:
		return nil, nil, nil
	}
}

func (s *Scheduler) maxWindows() int {
	if s.MaxWindowsPerLoop > 0 {
		return s.MaxWindowsPerLoop
	}
	return 50
}

// Run ticks until ctx is cancelled.
func (s *Scheduler) Run(ctx context.Context) {
	interval := s.Interval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_, _ = s.Tick(ctx)
		}
	}
}

// Tick runs one scheduler pass. It is a no-op while the upgrade lease is
// held (Paused) or when another instance holds the ScopeTaskForgeScheduler
// lease.
func (s *Scheduler) Tick(ctx context.Context) (SchedulerStats, error) {
	if s.Paused != nil && s.Paused(ctx) {
		return SchedulerStats{}, nil
	}
	stats := SchedulerStats{}
	if s.Leases != nil {
		ok, err := s.Leases.Acquire(ctx, lease.ScopeTaskForgeScheduler, s.Holder, s.LeaseTTL)
		if err != nil {
			return stats, err
		}
		if !ok {
			return stats, nil
		}
		stats.LeaseAcquired = true
	}
	now := s.now()
	loops, err := s.Store.ListLoops(ctx, "", "", "active", "", "", 500)
	if err != nil {
		return stats, err
	}
	stats.Loops = len(loops)
	for _, l := range loops {
		if len(l.PauseSources) > 0 {
			continue
		}
		if paused, err := s.projectPaused(ctx, l.ProjectUID); err != nil {
			return stats, err
		} else if paused {
			continue
		}
		if l.TaskID != "" {
			if paused, err := s.Store.taskPersistPaused(ctx, l.TaskID); err != nil {
				return stats, err
			} else if paused {
				continue
			}
		}
		spec, err := parseTrigger(l.Trigger, l.MinIntervalSec)
		if err != nil {
			continue
		}
		if spec.Kind == "event" || spec.Kind == "manual" {
			continue
		}
		starts, ends, err := s.dueWindows(l, spec, now)
		if err != nil {
			continue
		}
		grace := s.Grace
		if spec.GraceSeconds > 0 {
			grace = time.Duration(spec.GraceSeconds) * time.Second
		}
		if spec.Misfire == "at_most_one" && len(starts) > 1 {
			starts, ends = starts[len(starts)-1:], ends[len(ends)-1:]
		}
		for i := range starts {
			status := "pending"
			if !starts[i].After(now.Add(-grace)) { // older than grace
				if spec.Misfire == "at_most_one" && i < len(starts)-1 {
					status = "skipped"
				} else if spec.Misfire != "at_most_one" {
					status = "skipped"
				}
			}
			_, created, err := s.Store.CreateOccurrence(ctx, l.ID, spec.Kind, starts[i], ends[i], status, now)
			if err != nil {
				return stats, err
			}
			if created {
				stats.Created++
				if status == "skipped" {
					stats.Skipped++
				}
			}
		}
	}
	for _, l := range loops {
		if len(l.PauseSources) > 0 {
			continue
		}
		if paused, err := s.projectPaused(ctx, l.ProjectUID); err != nil {
			return stats, err
		} else if paused {
			continue
		}
		// Persist fence: a task-bound loop never dispatches while its main
		// task is Persist-paused; pending occurrences stay pending.
		if l.TaskID != "" {
			if paused, err := s.Store.taskPersistPaused(ctx, l.TaskID); err != nil {
				return stats, err
			} else if paused {
				continue
			}
		}
		// A4 (13/30 section 6): a task-bound loop never replays a wake once
		// its task is terminal; end it instead of dispatching.
		if l.TaskID != "" {
			var taskStatus string
			err := s.Store.DB.QueryRowContext(ctx, "SELECT status FROM tasks WHERE id = ?", l.TaskID).Scan(&taskStatus)
			terminal := errors.Is(err, sql.ErrNoRows) || (err == nil && (taskStatus == string(StateCompleted) || taskStatus == string(StateCancelled)))
			if terminal {
				if err := s.Store.SetLoopEnded(ctx, l.ID, now); err != nil {
					return stats, err
				}
				continue
			}
			if err != nil {
				return stats, err
			}
		}
		pending, err := s.Store.ListOccurrences(ctx, l.ID, "pending", 100)
		if err != nil {
			return stats, err
		}
		for _, occ := range pending {
			if l.MaxIterations > 0 && l.CurrentIteration >= l.MaxIterations {
				_ = s.Store.SetOccurrenceStatus(ctx, occ.ID, "skipped", now)
				stats.Skipped++
				continue
			}
			if s.MaxConcurrent > 0 {
				running, err := s.runningOccurrences(ctx, l.ProjectUID)
				if err != nil {
					return stats, err
				}
				if running >= s.MaxConcurrent {
					_ = s.Store.SetOccurrenceStatus(ctx, occ.ID, "wait_human", now)
					continue
				}
			}
			claimed, err := s.Store.ClaimOccurrence(ctx, occ.ID, "scheduler", s.Holder, s.LeaseTTL, now)
			if err != nil {
				return stats, err
			}
			if !claimed {
				continue
			}
			dispatchRef := NewID()
			it, err := s.Store.NextIteration(ctx, l.ID, occ.ID, dispatchRef, maxIterationsOf(l), now)
			if err != nil {
				if errors.Is(err, ErrIterationLimit) {
					_ = s.Store.SetOccurrenceStatus(ctx, occ.ID, "wait_human", now)
					continue
				}
				return stats, err
			}
			// A4 (13/30 section 6): a task-bound loop only ever wakes its own
			// task; an independent plan creates one execution task per trigger
			// and the occurrence back-references it.
			execTaskID := l.TaskID
			if execTaskID == "" {
				execTask, err := s.Store.CreateExecutionTaskForLoop(ctx, l, occ, now)
				if err != nil {
					return stats, err
				}
				execTaskID = execTask.ID
				if err := s.Store.BindOccurrenceTask(ctx, occ.ID, execTaskID, now); err != nil {
					return stats, err
				}
			}
			if err := s.enqueueKick(ctx, l, occ, it, execTaskID, now); err != nil {
				return stats, err
			}
			stats.Dispatched++
		}
	}
	return stats, nil
}

func maxIterationsOf(l *Loop) int { return l.MaxIterations }

func (s *Scheduler) projectPaused(ctx context.Context, projectUID string) (bool, error) {
	if projectUID == "" {
		return false, nil
	}
	p, err := s.Store.GetProject(ctx, projectUID)
	if errors.Is(err, ErrProjectNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if p.Status != "active" {
		return true, nil
	}
	return len(p.PauseSources) > 0, nil
}

func (s *Scheduler) runningOccurrences(ctx context.Context, projectUID string) (int, error) {
	var n int
	err := s.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM loop_occurrences o JOIN loops l ON l.id = o.loop_id WHERE l.project_uid = ? AND o.status IN ('dispatching','executing','verifying','judging')`, projectUID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("task: running occurrences: %w", err)
	}
	return n, nil
}

// triggerPayload builds the A3 two-segment (message + dispatch) loop.trigger
// payload (13/30 section 4.3/5). Empty segments mark a legacy loop without
// A2 target configuration; the controller/manager performs the actual send.
func triggerPayload(l *Loop, occ *Occurrence, it *Iteration, execTaskID string) map[string]any {
	return map[string]any{
		"loop_id": l.ID, "occurrence_id": occ.ID, "iteration_id": it.ID,
		"window_start": occ.WindowStart,
		"message": map[string]any{
			"room_id": l.TargetRoomID, "sender_type": l.SenderType, "sender_id": l.SenderID, "prompt": l.Prompt,
		},
		"dispatch": map[string]any{
			"target_kind": l.TargetKind, "target_id": l.TargetID, "task_id": execTaskID, "dispatch_ref": it.DispatchRef,
		},
	}
}

func (s *Scheduler) enqueueKick(ctx context.Context, l *Loop, occ *Occurrence, it *Iteration, execTaskID string, now time.Time) error {
	payload, _ := json.Marshal(map[string]any{
		"loop_id": l.ID, "occurrence_id": occ.ID, "iteration_id": it.ID,
		"iteration_n": it.N, "dispatch_ref": it.DispatchRef, "window_start": occ.WindowStart,
	})
	// A3 (13/30 section 5): the trigger event carries the two delivery
	// segments (message + dispatch). The controller/manager performs the
	// actual send; the service only produces the event. Empty segments mean
	// a legacy loop without A2 target configuration.
	trigger, _ := json.Marshal(triggerPayload(l, occ, it, execTaskID))
	if _, err := s.Store.DB.ExecContext(ctx, `INSERT INTO task_outbox (id, project_uid, task_id, event_kind, payload_json, status, attempts, available_at, created_at, updated_at) VALUES (?, ?, ?, 'loop.kick', ?, 'pending', 0, ?, ?, ?)`,
		NewID(), l.ProjectUID, nullStr(execTaskID), string(payload), now, now, now); err != nil {
		return fmt.Errorf("task: enqueue loop kick: %w", err)
	}
	if _, err := s.Store.DB.ExecContext(ctx, `INSERT INTO task_outbox (id, project_uid, task_id, event_kind, payload_json, status, attempts, available_at, created_at, updated_at) VALUES (?, ?, ?, 'loop.trigger', ?, 'pending', 0, ?, ?, ?)`,
		NewID(), l.ProjectUID, nullStr(execTaskID), string(trigger), now, now, now); err != nil {
		return fmt.Errorf("task: enqueue loop trigger: %w", err)
	}
	// The outbox write success is the accepted transition (acceptance is
	// never completion; delivered/answered come from the delivery report).
	if _, err := s.Store.DB.ExecContext(ctx, `UPDATE loop_occurrences SET status = 'accepted', updated_at = ? WHERE id = ? AND status = 'dispatching'`, now, occ.ID); err != nil {
		return fmt.Errorf("task: occurrence accepted: %w", err)
	}
	return nil
}
