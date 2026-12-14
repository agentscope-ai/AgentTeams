// Package lease provides the single-writer runtime leases used by the task
// scheduler/scanner (T5/T6). The kernel holds the lease for a scope; other
// instances stay read-only until it expires.
package lease

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ScopeTaskForgeWrite is the legacy shared task-module lease. The task module
// now acquires the per-role scopes below; production code no longer takes this
// scope (tests pin it for compatibility).
const ScopeTaskForgeWrite = "taskforge:write"

// The task module runs three independent single-writer roles. Each role keeps
// its own scope so replicas of the same role still exclude each other while the
// roles themselves can run concurrently in one process (a shared scope with
// per-role holders starves every role but the first lease winner).
const (
	// ScopeTaskForgeScheduler serialises loop-window scheduling across replicas.
	ScopeTaskForgeScheduler = "taskforge:scheduler"
	// ScopeTaskForgeScanner serialises the T6 recovery scan across replicas.
	ScopeTaskForgeScanner = "taskforge:scanner"
	// ScopeTaskForgeNotify serialises the task outbox publisher across replicas.
	ScopeTaskForgeNotify = "taskforge:notify"
)

// Store owns ops.runtime_leases.
type Store struct {
	DB  *sql.DB
	Now func() time.Time
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Acquire takes or renews the lease for scope. It reports true when holder
// owns the lease after the call.
func (s *Store) Acquire(ctx context.Context, scope, holder string, ttl time.Duration) (bool, error) {
	if scope == "" || holder == "" {
		return false, errors.New("lease: scope and holder are required")
	}
	if ttl <= 0 {
		return false, errors.New("lease: ttl must be positive")
	}
	now := s.now()
	until := now.Add(ttl)
	if _, err := s.DB.ExecContext(ctx,
		"INSERT IGNORE INTO runtime_leases (scope, holder, lease_until, version, updated_at) VALUES (?, ?, ?, 1, ?)",
		scope, holder, until, now); err != nil {
		return false, fmt.Errorf("lease: insert: %w", err)
	}
	res, err := s.DB.ExecContext(ctx,
		"UPDATE runtime_leases SET holder = ?, lease_until = ?, version = version + 1, updated_at = ? WHERE scope = ? AND lease_until <= ?",
		holder, until, now, scope, now)
	if err != nil {
		return false, fmt.Errorf("lease: takeover: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return true, nil
	}
	res, err = s.DB.ExecContext(ctx,
		"UPDATE runtime_leases SET lease_until = ?, version = version + 1, updated_at = ? WHERE scope = ? AND holder = ?",
		until, now, scope, holder)
	if err != nil {
		return false, fmt.Errorf("lease: renew: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return true, nil
	}
	return false, nil
}

// Release drops the lease when holder owns it. A stale release is a no-op.
func (s *Store) Release(ctx context.Context, scope, holder string) error {
	if _, err := s.DB.ExecContext(ctx, "DELETE FROM runtime_leases WHERE scope = ? AND holder = ?", scope, holder); err != nil {
		return fmt.Errorf("lease: release: %w", err)
	}
	return nil
}

// Holder reports the current owner and expiry.
func (s *Store) Holder(ctx context.Context, scope string) (holder string, until time.Time, ok bool, err error) {
	err = s.DB.QueryRowContext(ctx, "SELECT holder, lease_until FROM runtime_leases WHERE scope = ?", scope).
		Scan(&holder, &until)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, false, nil
	}
	if err != nil {
		return "", time.Time{}, false, fmt.Errorf("lease: holder: %w", err)
	}
	return holder, until, true, nil
}
