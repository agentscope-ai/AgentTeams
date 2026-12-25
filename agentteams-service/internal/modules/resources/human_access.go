package resources

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// HumanAccess is the expanded Human.spec accessibleTeams/accessibleWorkers
// scope (R2-6a).
type HumanAccess struct {
	Teams   []string
	Workers []string
}

// replaceHumanAccess rewrites one human's access scope inside the human
// import/upsert transaction. Empty and duplicate entries are dropped.
func replaceHumanAccess(ctx context.Context, tx *sql.Tx, humanUID string, teams, workers []string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM human_teams WHERE human_uid = ?", humanUID); err != nil {
		return fmt.Errorf("clear human teams %q: %w", humanUID, err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM human_workers WHERE human_uid = ?", humanUID); err != nil {
		return fmt.Errorf("clear human workers %q: %w", humanUID, err)
	}
	seenTeams := map[string]bool{}
	for _, team := range teams {
		team = strings.TrimSpace(team)
		if team == "" || seenTeams[team] {
			continue
		}
		seenTeams[team] = true
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO human_teams (human_uid, team_slug, updated_at) VALUES (?, ?, ?)",
			humanUID, team, now); err != nil {
			return fmt.Errorf("insert human team %q/%q: %w", humanUID, team, err)
		}
	}
	seenWorkers := map[string]bool{}
	for _, worker := range workers {
		worker = strings.TrimSpace(worker)
		if worker == "" || seenWorkers[worker] {
			continue
		}
		seenWorkers[worker] = true
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO human_workers (human_uid, worker_name, updated_at) VALUES (?, ?, ?)",
			humanUID, worker, now); err != nil {
			return fmt.Errorf("insert human worker %q/%q: %w", humanUID, worker, err)
		}
	}
	return nil
}

// GetHumanAccess reads the expanded scope ordered by name.
func (s *SQLStore) GetHumanAccess(ctx context.Context, humanUID string) (*HumanAccess, error) {
	out := &HumanAccess{}
	rows, err := s.DB.QueryContext(ctx,
		"SELECT team_slug FROM human_teams WHERE human_uid = ? ORDER BY team_slug", humanUID)
	if err != nil {
		return nil, fmt.Errorf("resources: list human teams: %w", err)
	}
	for rows.Next() {
		var team string
		if err := rows.Scan(&team); err != nil {
			rows.Close()
			return nil, fmt.Errorf("resources: scan human team: %w", err)
		}
		out.Teams = append(out.Teams, team)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resources: list human teams: %w", err)
	}
	rows, err = s.DB.QueryContext(ctx,
		"SELECT worker_name FROM human_workers WHERE human_uid = ? ORDER BY worker_name", humanUID)
	if err != nil {
		return nil, fmt.Errorf("resources: list human workers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var worker string
		if err := rows.Scan(&worker); err != nil {
			return nil, fmt.Errorf("resources: scan human worker: %w", err)
		}
		out.Workers = append(out.Workers, worker)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resources: list human workers: %w", err)
	}
	return out, nil
}

// ListHumanAccess returns every human's expanded access scope keyed by
// human_uid, ordered by kind and name for stable verification output.
func (s *SQLStore) ListHumanAccess(ctx context.Context) (map[string]*HumanAccess, error) {
	out := map[string]*HumanAccess{}
	rows, err := s.DB.QueryContext(ctx,
		"SELECT human_uid, team_slug FROM human_teams ORDER BY human_uid, team_slug")
	if err != nil {
		return nil, fmt.Errorf("resources: list human teams: %w", err)
	}
	for rows.Next() {
		var uid, team string
		if err := rows.Scan(&uid, &team); err != nil {
			rows.Close()
			return nil, fmt.Errorf("resources: scan human team: %w", err)
		}
		acc := out[uid]
		if acc == nil {
			acc = &HumanAccess{}
			out[uid] = acc
		}
		acc.Teams = append(acc.Teams, team)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("resources: list human teams: %w", err)
	}
	rows.Close()

	rows, err = s.DB.QueryContext(ctx,
		"SELECT human_uid, worker_name FROM human_workers ORDER BY human_uid, worker_name")
	if err != nil {
		return nil, fmt.Errorf("resources: list human workers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var uid, worker string
		if err := rows.Scan(&uid, &worker); err != nil {
			return nil, fmt.Errorf("resources: scan human worker: %w", err)
		}
		acc := out[uid]
		if acc == nil {
			acc = &HumanAccess{}
			out[uid] = acc
		}
		acc.Workers = append(acc.Workers, worker)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resources: list human workers: %w", err)
	}
	return out, nil
}

// ResolveHumanUID maps the human username (metadata.name) to human_uid.
func (s *SQLStore) ResolveHumanUID(ctx context.Context, username string) (string, error) {
	rec, err := s.GetHumanByUsername(ctx, username)
	if err != nil {
		return "", err
	}
	return rec.HumanUID, nil
}

// ErrNoProjectRole marks a human with no grant on a project.
var ErrNoProjectRole = errors.New("resources: no project role")

// EffectiveProjectRole implements Q5 (R2-0 代拍): a direct project_members
// row wins over any inherited team grant; otherwise a team grant maps
// access_mode rw->contributor, ro->reader. It returns ErrNoProjectRole when
// neither applies.
func (s *SQLStore) EffectiveProjectRole(ctx context.Context, projectUID, humanUID string) (string, error) {
	// seekdb rejects an ENUM column compared with a plain string literal
	// (ERROR 1210); a binary-collation literal works on MySQL 8 and seekdb.
	var role string
	err := s.DB.QueryRowContext(ctx,
		"SELECT role FROM project_members WHERE project_uid = ? AND principal_type = 'human' COLLATE utf8mb4_bin AND principal_uid = ?",
		projectUID, humanUID).Scan(&role)
	switch {
	case err == nil:
		return role, nil
	case !errors.Is(err, sql.ErrNoRows):
		return "", fmt.Errorf("resources: direct project role: %w", err)
	}

	var mode string
	err = s.DB.QueryRowContext(ctx, `
SELECT pt.access_mode
FROM project_teams pt
JOIN teams t ON t.team_uid = pt.team_uid
JOIN human_teams ht ON ht.team_slug = t.team_slug
WHERE pt.project_uid = ? AND ht.human_uid = ?
ORDER BY (pt.access_mode = 'rw' COLLATE utf8mb4_bin) DESC
LIMIT 1`, projectUID, humanUID).Scan(&mode)
	switch {
	case err == nil:
		if mode == "rw" {
			return "contributor", nil
		}
		return "reader", nil
	case errors.Is(err, sql.ErrNoRows):
		return "", ErrNoProjectRole
	default:
		return "", fmt.Errorf("resources: team project role: %w", err)
	}
}
