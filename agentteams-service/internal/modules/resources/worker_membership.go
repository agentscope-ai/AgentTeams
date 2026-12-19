package resources

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// WorkerMembership is the imported Team membership of one worker. res.workers
// has no role column (T1 §8), so the WorkerResponse team/role fields are
// enriched from this row when present.
type WorkerMembership struct {
	WorkerName string
	TeamUID    string
	TeamSlug   string
	Role       string
}

// WorkerMembershipStore is the read face used by the workers handler.
type WorkerMembershipStore interface {
	GetWorkerMembership(ctx context.Context, workerName string) (*WorkerMembership, error)
	ListWorkerMemberships(ctx context.Context) (map[string]*WorkerMembership, error)
}

// GetWorkerMembership returns nil, nil when the worker has no imported
// membership (standalone worker).
func (s *SQLStore) GetWorkerMembership(ctx context.Context, workerName string) (*WorkerMembership, error) {
	m := &WorkerMembership{}
	err := s.DB.QueryRowContext(ctx,
		"SELECT worker_name, team_uid, team_slug, role FROM worker_memberships WHERE worker_name = ?",
		workerName).Scan(&m.WorkerName, &m.TeamUID, &m.TeamSlug, &m.Role)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("resources: get membership %q: %w", workerName, err)
	}
	return m, nil
}

// ListWorkerMemberships returns all memberships keyed by worker name.
func (s *SQLStore) ListWorkerMemberships(ctx context.Context) (map[string]*WorkerMembership, error) {
	rows, err := s.DB.QueryContext(ctx,
		"SELECT worker_name, team_uid, team_slug, role FROM worker_memberships")
	if err != nil {
		return nil, fmt.Errorf("resources: list memberships: %w", err)
	}
	defer rows.Close()
	out := map[string]*WorkerMembership{}
	for rows.Next() {
		m := &WorkerMembership{}
		if err := rows.Scan(&m.WorkerName, &m.TeamUID, &m.TeamSlug, &m.Role); err != nil {
			return nil, fmt.Errorf("resources: scan membership: %w", err)
		}
		out[m.WorkerName] = m
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resources: list memberships: %w", err)
	}
	return out, nil
}

// replaceTeamMemberships rewrites all memberships of one team inside the
// team-import transaction. A worker moved to another team is upserted by its
// primary key, so the stale row does not survive (unless a stale Team CR is
// imported later, which the import order must avoid).
func replaceTeamMemberships(ctx context.Context, tx *sql.Tx, teamUID, teamSlug string, refs []TeamWorkerRef, now time.Time) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM worker_memberships WHERE team_uid = ?", teamUID); err != nil {
		return fmt.Errorf("clear memberships for %q: %w", teamSlug, err)
	}
	for _, ref := range refs {
		if ref.Role != "team_leader" && ref.Role != "worker" {
			return fmt.Errorf("worker %q has invalid role %q", ref.Name, ref.Role)
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO worker_memberships (worker_name, team_uid, team_slug, role, updated_at) VALUES (?, ?, ?, ?, ?) "+
				"ON DUPLICATE KEY UPDATE team_uid = VALUES(team_uid), team_slug = VALUES(team_slug), role = VALUES(role), updated_at = VALUES(updated_at)",
			ref.Name, teamUID, teamSlug, ref.Role, now); err != nil {
			return fmt.Errorf("insert membership %q: %w", ref.Name, err)
		}
	}
	return nil
}

var _ WorkerMembershipStore = (*SQLStore)(nil)
