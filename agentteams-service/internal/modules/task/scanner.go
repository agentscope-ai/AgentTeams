package task

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/lease"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/opsqual"
)

// ScanStats summarises one scanner pass.
type ScanStats struct {
	LeaseAcquired bool `json:"lease_acquired"`
	Unblocked     int  `json:"unblocked"`
	Wakes         int  `json:"wakes"`
	Occurrences   int  `json:"occurrences"`
	// Fragmentation counts suspected_loop_fragmentation wakes.
	Fragmentation int `json:"fragmentation"`
	// CheckpointsPruned counts checkpoints removed by the retention policy.
	CheckpointsPruned int `json:"checkpoints_pruned"`
	// ApprovalsExpired counts pending approvals rejected by timeout.
	ApprovalsExpired int `json:"approvals_expired"`
	// IdleTeams / IdleEscalations count the A4 idle judgement (13/30 §6).
	IdleTeams       int `json:"idle_teams"`
	IdleEscalations int `json:"idle_escalations"`
}

// Scanner is the T6 recovery scanner: it periodically looks for stuck
// states and wakes the relevant owner through task_outbox. It never
// mutates business task state (only lease/occurrence scheduling state and
// the L1 blocked -> planned unblock path).
type Scanner struct {
	Store *Store
	// Paused, when set and true, skips the scan (module upgrade window).
	Paused func(ctx context.Context) bool
	// FragmentationThreshold is the simple-task count per goal_ref that
	// triggers a suspected_loop_fragmentation wake (default 3).
	FragmentationThreshold int
	Leases                 *lease.Store
	Holder                 string
	Clock                  func() time.Time
	Interval               time.Duration
	LeaseTTL               time.Duration
	SubmittedTimeout       time.Duration
	OccurrenceGrace        time.Duration
	IterationTimeout       time.Duration
	// Idle judgement (A4, 13/30 section 6): a team whose board has no
	// non-terminal task and that saw no progress for IdleQuiet is idle; the
	// stalled watchdog escalates every IdleEscalateAfter IdleWindow spans.
	IdleQuiet         time.Duration
	IdleWindow        time.Duration
	IdleEscalateAfter int
}

// NewScanner returns a scanner with the 23 §6 defaults.
func NewScanner(store *Store, leases *lease.Store) *Scanner {
	return &Scanner{Store: store, Leases: leases, Holder: "task-scanner", Interval: 30 * time.Second, LeaseTTL: 30 * time.Second, SubmittedTimeout: 24 * time.Hour, OccurrenceGrace: 10 * time.Minute, IterationTimeout: 30 * time.Minute, IdleQuiet: 2 * time.Second, IdleWindow: 600 * time.Second, IdleEscalateAfter: 3}
}

func (s *Scanner) now() time.Time {
	if s.Clock != nil {
		return s.Clock().UTC()
	}
	return time.Now().UTC()
}

// ScanOnce runs one recovery pass.
func (s *Scanner) ScanOnce(ctx context.Context) (ScanStats, error) {
	if s.Paused != nil && s.Paused(ctx) {
		return ScanStats{}, nil
	}
	stats := ScanStats{}
	if s.Leases != nil {
		ok, err := s.Leases.Acquire(ctx, lease.ScopeTaskForgeScanner, s.Holder, s.LeaseTTL)
		if err != nil {
			return stats, err
		}
		if !ok {
			return stats, nil
		}
		stats.LeaseAcquired = true
	}
	now := s.now()
	if err := s.scanUnblocks(ctx, now, &stats); err != nil {
		return stats, err
	}
	if err := s.scanExpiredLeases(ctx, now, &stats); err != nil {
		return stats, err
	}
	if err := s.scanReady(ctx, now, &stats); err != nil {
		return stats, err
	}
	if err := s.scanSubmitted(ctx, now, &stats); err != nil {
		return stats, err
	}
	if err := s.scanDivergence(ctx, now, &stats); err != nil {
		return stats, err
	}
	if err := s.scanOccurrences(ctx, now, &stats); err != nil {
		return stats, err
	}
	if err := s.scanIterations(ctx, now, &stats); err != nil {
		return stats, err
	}
	if err := s.scanFragmentation(ctx, now, &stats); err != nil {
		return stats, err
	}
	if err := s.scanCheckpoints(ctx, now, &stats); err != nil {
		return stats, err
	}
	if err := s.scanIdle(ctx, now, &stats); err != nil {
		return stats, err
	}
	expired, err := s.Store.ExpireApprovals(ctx, now)
	if err != nil {
		return stats, err
	}
	stats.ApprovalsExpired = expired
	return stats, nil
}

// RunWorker runs the scheduler and scanner sequentially on one lease.
func RunWorker(ctx context.Context, sched *Scheduler, sc *Scanner, interval time.Duration) {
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
			if sched != nil {
				_, _ = sched.Tick(ctx)
			}
			if sc != nil {
				_, _ = sc.ScanOnce(ctx)
			}
		}
	}
}

func (s *Scanner) scanUnblocks(ctx context.Context, now time.Time, stats *ScanStats) error {
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT c.task_id FROM task_unblock_conditions c JOIN tasks t ON t.id = c.task_id WHERE c.satisfied_at IS NULL AND t.status = 'blocked' LIMIT 200`)
	if err != nil {
		return fmt.Errorf("task: scan unblocks: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	a := Actor{Type: "system", ID: "t6-scanner"}
	for _, id := range ids {
		if _, err := s.Store.UnblockTask(ctx, id, a); err == nil {
			stats.Unblocked++
		}
	}
	return nil
}

func (s *Scanner) wake(ctx context.Context, key, projectUID, taskID, kind string, payload map[string]any, now time.Time) (bool, error) {
	idem := "scanner:" + key
	res, err := s.Store.DB.ExecContext(ctx, "INSERT IGNORE INTO "+opsqual.Table("idempotency_keys")+" (idem_key, principal_id, request_hash, worker_name, response_status, response_body, created_at, expires_at) VALUES (?, '', '', 'scanner', 200, '{}', ?, ?)",
		idem, now, now.Add(24*time.Hour))
	if err != nil {
		return false, fmt.Errorf("task: scanner idem: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	if payload == nil {
		payload = map[string]any{}
	}
	if taskID != "" {
		payload["task_id"] = taskID
	}
	raw, _ := json.Marshal(payload)
	var tid any
	if taskID != "" {
		tid = taskID
	}
	if _, err := s.Store.DB.ExecContext(ctx, `INSERT INTO task_outbox (id, project_uid, task_id, event_kind, payload_json, status, attempts, available_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 'pending', 0, ?, ?, ?)`,
		NewID(), projectUID, tid, kind, string(raw), now, now, now); err != nil {
		return false, fmt.Errorf("task: scanner outbox: %w", err)
	}
	return true, nil
}

func (s *Scanner) scanExpiredLeases(ctx context.Context, now time.Time, stats *ScanStats) error {
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT id, COALESCE(project_uid,'') FROM tasks WHERE lease_until IS NOT NULL AND lease_until < ? AND status NOT IN ('completed','cancelled','revision','blocked') LIMIT 200`, now)
	if err != nil {
		return fmt.Errorf("task: scan leases: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, project string
		if err := rows.Scan(&id, &project); err != nil {
			return err
		}
		ok, err := s.wake(ctx, "task.lease_expired:"+id, project, id, "task.lease_expired", map[string]any{"reason": "lease_expired"}, now)
		if err != nil {
			return err
		}
		if ok {
			stats.Wakes++
		}
	}
	return rows.Err()
}

func (s *Scanner) scanReady(ctx context.Context, now time.Time, stats *ScanStats) error {
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT t.id, t.project_uid FROM tasks t JOIN projects p ON p.project_uid = t.project_uid WHERE t.status = 'planned' AND p.status = 'active' AND NOT EXISTS (SELECT 1 FROM task_dependencies d WHERE d.task_id = t.id AND d.state = 'pending') LIMIT 200`)
	if err != nil {
		return fmt.Errorf("task: scan ready: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, project string
		if err := rows.Scan(&id, &project); err != nil {
			return err
		}
		ok, err := s.wake(ctx, "task.ready:"+id, project, id, "task.ready", map[string]any{"reason": "ready_to_dispatch"}, now)
		if err != nil {
			return err
		}
		if ok {
			stats.Wakes++
		}
	}
	return rows.Err()
}

func (s *Scanner) scanSubmitted(ctx context.Context, now time.Time, stats *ScanStats) error {
	cutoff := now.Add(-s.SubmittedTimeout)
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT id, COALESCE(project_uid,'') FROM tasks WHERE status = 'submitted' AND updated_at < ? LIMIT 200`, cutoff)
	if err != nil {
		return fmt.Errorf("task: scan submitted: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, project string
		if err := rows.Scan(&id, &project); err != nil {
			return err
		}
		ok, err := s.wake(ctx, "task.acceptance_overdue:"+id, project, id, "task.acceptance_overdue", map[string]any{"reason": "acceptance_timeout"}, now)
		if err != nil {
			return err
		}
		if ok {
			stats.Wakes++
		}
	}
	return rows.Err()
}

func (s *Scanner) scanDivergence(ctx context.Context, now time.Time, stats *ScanStats) error {
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT id, COALESCE(project_uid,'') FROM tasks WHERE needs_reconcile = 1 LIMIT 200`)
	if err != nil {
		return fmt.Errorf("task: scan divergence: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, project string
		if err := rows.Scan(&id, &project); err != nil {
			return err
		}
		ok, err := s.wake(ctx, "task.divergence:"+id, project, id, "task.divergence", map[string]any{"reason": "needs_reconcile"}, now)
		if err != nil {
			return err
		}
		if ok {
			stats.Wakes++
		}
	}
	return rows.Err()
}

func (s *Scanner) scanOccurrences(ctx context.Context, now time.Time, stats *ScanStats) error {
	cutoff := now.Add(-s.OccurrenceGrace)
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT o.id, COALESCE(l.project_uid,'') FROM loop_occurrences o JOIN loops l ON l.id = o.loop_id WHERE o.status IN ('pending','dispatching') AND o.updated_at < ? LIMIT 200`, cutoff)
	if err != nil {
		return fmt.Errorf("task: scan occurrences: %w", err)
	}
	type row struct{ id, project string }
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.project); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range list {
		if err := s.Store.SetOccurrenceStatus(ctx, r.id, "wait_human", now); err != nil {
			return err
		}
		stats.Occurrences++
		ok, err := s.wake(ctx, "loop.occurrence_overdue:"+r.id, r.project, "", "loop.occurrence_overdue", map[string]any{"occurrence_id": r.id}, now)
		if err != nil {
			return err
		}
		if ok {
			stats.Wakes++
		}
	}
	return nil
}

func (s *Scanner) scanIterations(ctx context.Context, now time.Time, stats *ScanStats) error {
	cutoff := now.Add(-s.IterationTimeout)
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT i.id, COALESCE(l.project_uid,'') FROM loop_iterations i JOIN loops l ON l.id = i.loop_id WHERE i.status IN ('dispatching','executing','verifying') AND i.updated_at < ? LIMIT 200`, cutoff)
	if err != nil {
		return fmt.Errorf("task: scan iterations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, project string
		if err := rows.Scan(&id, &project); err != nil {
			return err
		}
		ok, err := s.wake(ctx, "loop.iteration_stuck:"+id, project, "", "loop.iteration_stuck", map[string]any{"iteration_id": id}, now)
		if err != nil {
			return err
		}
		if ok {
			stats.Wakes++
		}
	}
	return rows.Err()
}

// scanFragmentation implements the loop-fragmentation check: more than
// FragmentationThreshold simple tasks sharing one goal_ref under the same
// project produce a deduped suspected_loop_fragmentation wake. It never
// merges or mutates tasks.
func (s *Scanner) scanFragmentation(ctx context.Context, now time.Time, stats *ScanStats) error {
	threshold := s.FragmentationThreshold
	if threshold <= 0 {
		threshold = 3
	}
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT COALESCE(project_uid,''), COALESCE(metadata_json, '{}') FROM tasks WHERE status NOT IN ('completed','cancelled','revision','blocked') LIMIT 2000`)
	if err != nil {
		return fmt.Errorf("task: fragmentation scan: %w", err)
	}
	defer rows.Close()
	counts := map[string]int{}
	goals := map[string]string{}
	projects := map[string]string{}
	for rows.Next() {
		var projectUID string
		var raw []byte
		if err := rows.Scan(&projectUID, &raw); err != nil {
			return err
		}
		var meta map[string]any
		if err := json.Unmarshal(raw, &meta); err != nil {
			continue
		}
		goal, _ := meta["goal_ref"].(string)
		if goal == "" {
			continue
		}
		if complexity, _ := meta["complexity"].(string); complexity != "" && complexity != "simple" {
			continue
		}
		key := projectUID + "\x00" + goal
		counts[key]++
		goals[key] = goal
		projects[key] = projectUID
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for key, n := range counts {
		if n <= threshold {
			continue
		}
		ok, err := s.wake(ctx, "fragmentation:"+key, projects[key], "", "suspected_loop_fragmentation", map[string]any{
			"goal_ref": goals[key], "simple_tasks": n, "threshold": threshold}, now)
		if err != nil {
			return err
		}
		if ok {
			stats.Fragmentation++
		}
	}
	return nil
}
