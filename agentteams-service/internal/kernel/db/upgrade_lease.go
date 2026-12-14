package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// AcquireUpgradeLease takes the kernel-wide ops.upgrade_leases row used to
// serialize module activation (55 §5). It returns an idempotent release func.
func AcquireUpgradeLease(ctx context.Context, ops *sql.DB, holder string, ttl time.Duration) (func(), error) {
	if ops == nil || holder == "" {
		return nil, errors.New("db: ops pool and holder are required")
	}
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	seconds := int64(ttl / time.Second)
	if _, err := ops.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS upgrade_leases (
		scope VARCHAR(128) NOT NULL PRIMARY KEY, holder_id VARCHAR(128) NOT NULL,
		lease_until DATETIME(6) NOT NULL, version BIGINT NOT NULL DEFAULT 1,
		updated_at DATETIME(6) NOT NULL)`); err != nil {
		return nil, fmt.Errorf("db: ensure upgrade_leases: %w", err)
	}
	if _, err := ops.ExecContext(ctx, `INSERT IGNORE INTO upgrade_leases (scope, holder_id, lease_until, version, updated_at)
		VALUES ('kernel:upgrade', ?, DATE_ADD(NOW(6), INTERVAL ? SECOND), 1, NOW(6))`, holder, seconds); err != nil {
		return nil, fmt.Errorf("db: insert upgrade lease: %w", err)
	}
	res, err := ops.ExecContext(ctx, `UPDATE upgrade_leases SET holder_id = ?, lease_until = DATE_ADD(NOW(6), INTERVAL ? SECOND), version = version + 1, updated_at = NOW(6)
		WHERE scope = 'kernel:upgrade' AND lease_until <= NOW(6)`, holder, seconds)
	if err != nil {
		return nil, fmt.Errorf("db: take over upgrade lease: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		res, err = ops.ExecContext(ctx, `UPDATE upgrade_leases SET lease_until = DATE_ADD(NOW(6), INTERVAL ? SECOND), version = version + 1, updated_at = NOW(6)
			WHERE scope = 'kernel:upgrade' AND holder_id = ?`, seconds, holder)
		if err != nil {
			return nil, fmt.Errorf("db: renew upgrade lease: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil, errors.New("db: upgrade lease is held by another instance")
		}
	}
	var version int64
	if err := ops.QueryRowContext(ctx, "SELECT version FROM upgrade_leases WHERE scope = 'kernel:upgrade' AND holder_id = ?", holder).Scan(&version); err != nil {
		return nil, fmt.Errorf("db: read upgrade lease version: %w", err)
	}
	released := false
	return func() {
		if released {
			return
		}
		released = true
		rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = ops.ExecContext(rctx, "DELETE FROM upgrade_leases WHERE scope = 'kernel:upgrade' AND holder_id = ? AND version = ?", holder, version)
	}, nil
}
