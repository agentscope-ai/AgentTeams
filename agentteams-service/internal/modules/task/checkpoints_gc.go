package task

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

const (
	// checkpointAutoRetention keeps the newest N auto checkpoints per task.
	checkpointAutoRetention = 20
	// checkpointManualTTL is the non-pinned manual/pre_restore lifetime
	// (pinned checkpoints are exempt).
	checkpointManualTTL = 90 * 24 * time.Hour
)

// PruneCheckpoints applies the checkpoint retention policy: newest 20 auto
// checkpoints are kept per task, other non-pinned
// checkpoints expire after 90 days (or their explicit expires_at), and
// pinned checkpoints are never removed. It returns the deleted count.
func (s *Store) PruneCheckpoints(ctx context.Context, now time.Time) (int, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT checkpoint_id, task_id, kind, pinned, expires_at, created_at FROM task_checkpoints ORDER BY task_id, created_at DESC, seq DESC")
	if err != nil {
		return 0, fmt.Errorf("task: prune checkpoints: %w", err)
	}
	seen := map[string]int{}
	var deleteIDs []string
	for rows.Next() {
		var id, taskID, kind string
		var pinned bool
		var expiresAt sql.NullTime
		var createdAt time.Time
		if err := rows.Scan(&id, &taskID, &kind, &pinned, &expiresAt, &createdAt); err != nil {
			rows.Close()
			return 0, err
		}
		if pinned {
			continue
		}
		keep := true
		switch kind {
		case "auto", "pre_dispatch", "pre_restore_auto":
			seen[taskID]++
			if seen[taskID] > checkpointAutoRetention {
				keep = false
			}
		case "manual", "pre_restore":
			// exempt from the TTL and the auto cap
			keep = !expiresAt.Valid || !expiresAt.Time.Before(now.Add(-checkpointManualTTL))
		default:
			if expiresAt.Valid && expiresAt.Time.Before(now) {
				keep = false
			}
		}
		if keep && expiresAt.Valid && expiresAt.Time.Before(now) {
			keep = false
		}
		if !keep {
			deleteIDs = append(deleteIDs, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range deleteIDs {
		if _, err := s.DB.ExecContext(ctx, "DELETE FROM task_checkpoints WHERE checkpoint_id = ?", id); err != nil {
			return 0, fmt.Errorf("task: prune checkpoint %s: %w", id, err)
		}
	}
	return len(deleteIDs), nil
}

// scanCheckpoints is the scanner hook for the checkpoint retention policy.
func (s *Scanner) scanCheckpoints(ctx context.Context, now time.Time, stats *ScanStats) error {
	n, err := s.Store.PruneCheckpoints(ctx, now)
	if err != nil {
		return err
	}
	stats.CheckpointsPruned = n
	return nil
}
