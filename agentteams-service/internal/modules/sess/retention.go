package sess

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Recommended D8 baseline (not yet user-approved): 90 days hot + archive,
// 30-day soft-delete recovery window. Automatic destructive purge is not
// wired by this slice; callers opt in explicitly through SoftDeleteSession /
// PurgeSession.
const (
	DefaultRetentionDays       = 90
	DefaultSoftDeleteGraceDays = 30
	MaxRetentionListLimit      = 500
	DefaultRetentionListLimit  = 100
)

// RetentionPolicy is the service-layer retention configuration. HotDays
// governs expires_at for default/hot sessions; SoftDeleteGraceDays is the
// minimum age before a soft-deleted session is considered purgeable.
type RetentionPolicy struct {
	HotDays             int
	SoftDeleteGraceDays int
}

func (p RetentionPolicy) hotDays() int {
	if p.HotDays <= 0 {
		return DefaultRetentionDays
	}
	return p.HotDays
}

func (p RetentionPolicy) softDeleteGraceDays() int {
	if p.SoftDeleteGraceDays <= 0 {
		return DefaultSoftDeleteGraceDays
	}
	return p.SoftDeleteGraceDays
}

// computeExpiresAt assigns the D8 hot expiry. long/legal_hold classes carry no
// automatic TTL (legal_hold is also enforced by the legal_hold column).
func computeExpiresAt(now time.Time, class string, legalHold bool, hotDays int) *time.Time {
	if class == "" {
		class = RetentionDefault
	}
	if legalHold || class == RetentionLegalHold || class == RetentionLong {
		return nil
	}
	if hotDays <= 0 {
		hotDays = DefaultRetentionDays
	}
	t := now.UTC().AddDate(0, 0, hotDays)
	return &t
}

// ExpiredSessions lists non-deleted, non-archived sessions whose hot TTL has
// elapsed. It is read-only: this slice never archives or purges automatically.
func (s *Store) ExpiredSessions(ctx context.Context, now time.Time, limit int) ([]Session, error) {
	limit = clampLimit(limit, DefaultRetentionListLimit, MaxRetentionListLimit)
	rows, err := s.DB.QueryContext(ctx, "SELECT "+sessionColumns+" FROM sessions WHERE expires_at IS NOT NULL AND expires_at <= ? AND legal_hold = 0 AND deleted_at IS NULL AND archived_at IS NULL AND status IN ('active','ended') ORDER BY expires_at ASC, session_id ASC LIMIT ?",
		now.UTC().Truncate(time.Microsecond), limit)
	if err != nil {
		return nil, fmt.Errorf("sess: expired sessions: %w", err)
	}
	defer rows.Close()
	out := make([]Session, 0, limit)
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("sess: scan expired session: %w", err)
		}
		out = append(out, *sess)
	}
	return out, rows.Err()
}

// PurgeableSessions lists soft-deleted sessions past the recovery window and
// without a legal hold. It is a candidate list only; PurgeSession is an
// explicit operator action.
func (s *Store) PurgeableSessions(ctx context.Context, now time.Time, limit int) ([]Session, error) {
	limit = clampLimit(limit, DefaultRetentionListLimit, MaxRetentionListLimit)
	cutoff := now.UTC().AddDate(0, 0, -s.Retention.softDeleteGraceDays()).Truncate(time.Microsecond)
	rows, err := s.DB.QueryContext(ctx, "SELECT "+sessionColumns+" FROM sessions WHERE status = 'deleted' AND deleted_at IS NOT NULL AND deleted_at <= ? AND legal_hold = 0 ORDER BY deleted_at ASC, session_id ASC LIMIT ?", cutoff, limit)
	if err != nil {
		return nil, fmt.Errorf("sess: purgeable sessions: %w", err)
	}
	defer rows.Close()
	out := make([]Session, 0, limit)
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("sess: scan purgeable session: %w", err)
		}
		out = append(out, *sess)
	}
	return out, rows.Err()
}

// SoftDeleteSession hides a session from normal reads while keeping content
// and evidence. The soft-delete recovery window is policy configured; a later
// PurgeSession is the only destructive step.
func (s *Store) SoftDeleteSession(ctx context.Context, sessionID, requestedBy, reason string) error {
	if requestedBy == "" {
		return fmt.Errorf("%w: requested_by is required", ErrInvalidSession)
	}
	if err := maxRunes("reason", reason, 512); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidSession, err)
	}
	now := s.now()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sess: soft delete begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	sess, err := s.selectSessionForUpdate(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	if sess.LegalHold {
		return ErrLegalHold
	}
	if sess.Status == StatusDeleted {
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, "UPDATE sessions SET status = ?, deleted_at = ?, updated_at = ? WHERE session_id = ?",
		StatusDeleted, now, now, sessionID); err != nil {
		return fmt.Errorf("sess: soft delete session: %w", err)
	}
	deletionID := s.newID("del_")
	if err := insertDeletion(ctx, tx, deletionID, sessionID, requestedBy, reason, "soft", "pending", now, nil); err != nil {
		return err
	}
	if err := insertOutbox(ctx, tx, "session.soft_deleted", sess, map[string]any{
		"session_id": sessionID, "mode": "soft", "deletion_id": deletionID,
	}, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sess: soft delete commit: %w", err)
	}
	return nil
}

// PurgeSession hard-deletes transcript content (events/gaps/grants/handoffs)
// and keeps a session tombstone plus a session_deletions ledger row. Blob GC
// is intentionally not part of this slice.
func (s *Store) PurgeSession(ctx context.Context, sessionID, requestedBy, reason string) error {
	if requestedBy == "" {
		return fmt.Errorf("%w: requested_by is required", ErrInvalidSession)
	}
	if err := maxRunes("reason", reason, 512); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidSession, err)
	}
	now := s.now()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sess: purge begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	sess, err := s.selectSessionForUpdate(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	if sess.LegalHold {
		return ErrLegalHold
	}
	for _, stmt := range []string{
		"DELETE FROM session_events WHERE session_id = ?",
		"DELETE FROM session_gaps WHERE session_id = ?",
		"DELETE FROM session_grants WHERE session_id = ?",
		"DELETE FROM session_handoffs WHERE session_id = ?",
	} {
		if _, err := tx.ExecContext(ctx, stmt, sessionID); err != nil {
			return fmt.Errorf("sess: purge content: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE sessions SET status = ?, title = NULL, deleted_at = COALESCE(deleted_at, ?), last_seq = 0, event_count = 0, content_bytes = 0, updated_at = ? WHERE session_id = ?",
		StatusDeleted, now, now, sessionID); err != nil {
		return fmt.Errorf("sess: purge session row: %w", err)
	}
	deletionID := s.newID("del_")
	if err := insertDeletion(ctx, tx, deletionID, sessionID, requestedBy, reason, "hard", "purged", now, &now); err != nil {
		return err
	}
	if err := insertOutbox(ctx, tx, "session.purged", sess, map[string]any{
		"session_id": sessionID, "mode": "hard", "deletion_id": deletionID,
	}, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sess: purge commit: %w", err)
	}
	return nil
}

func insertDeletion(ctx context.Context, tx *sql.Tx, deletionID, sessionID, requestedBy, reason, mode, state string, createdAt time.Time, purgedAt *time.Time) error {
	var reasonArg any
	if reason != "" {
		reasonArg = reason
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO session_deletions (deletion_id, session_id, requested_by, reason, mode, state, created_at, purged_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		deletionID, sessionID, requestedBy, reasonArg, mode, state, createdAt, purgedAt); err != nil {
		return fmt.Errorf("sess: insert deletion ledger: %w", err)
	}
	return nil
}

func clampLimit(limit, def, max int) int {
	if limit <= 0 {
		return def
	}
	if limit > max {
		return max
	}
	return limit
}
