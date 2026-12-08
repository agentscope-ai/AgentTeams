package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// A4 (13/30 section 6): completion/idle judgement.
//
// A team is idle when the task board holds no non-terminal task and no
// progress has been observed for at least the quiet window (the spec's
// "members silent for >= 2s"). The idle clock is monotonic per idle epoch:
// any fresh progress clears it, and the stalled watchdog escalates once the
// epoch spans IdleEscalateAfter consecutive IdleWindow windows.

// TeamIdleState mirrors work.team_idle_state.
type TeamIdleState struct {
	TeamID         string
	IdleSince      time.Time
	LastProgressAt time.Time
	StalledWindows int
	EscalatedAt    time.Time
	EscalatedCount int
	UpdatedAt      time.Time
}

const teamIdleColumns = "team_id, idle_since, last_progress_at, stalled_windows, escalated_at, escalated_count, updated_at"

// TeamBoardBusy reports whether the team still has a non-terminal task.
func (s *Store) TeamBoardBusy(ctx context.Context, teamID string) (bool, error) {
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE status NOT IN ('completed','cancelled','revision') AND (team_id = ? OR executing_team_id = ?)`, teamID, teamID).Scan(&n); err != nil {
		return false, fmt.Errorf("task: team board busy: %w", err)
	}
	return n > 0, nil
}

// TeamProgress returns the latest progress timestamp of a team (task updates,
// loop occurrence updates); the zero time means no progress was ever seen.
func (s *Store) TeamProgress(ctx context.Context, teamID string) (time.Time, error) {
	var maxTask, maxOcc sql.NullTime
	if err := s.DB.QueryRowContext(ctx, `SELECT MAX(updated_at) FROM tasks WHERE team_id = ? OR executing_team_id = ?`, teamID, teamID).Scan(&maxTask); err != nil {
		return time.Time{}, fmt.Errorf("task: team progress tasks: %w", err)
	}
	if err := s.DB.QueryRowContext(ctx, `SELECT MAX(o.updated_at) FROM loop_occurrences o JOIN loops l ON l.id = o.loop_id WHERE l.team_uid = ?`, teamID).Scan(&maxOcc); err != nil {
		return time.Time{}, fmt.Errorf("task: team progress occurrences: %w", err)
	}
	out := time.Time{}
	if maxTask.Valid {
		out = maxTask.Time
	}
	if maxOcc.Valid && maxOcc.Time.After(out) {
		out = maxOcc.Time
	}
	return out.UTC(), nil
}

// GetTeamIdle reads one team idle row; a missing row is a zero state.
func (s *Store) GetTeamIdle(ctx context.Context, teamID string) (*TeamIdleState, error) {
	row := s.DB.QueryRowContext(ctx, "SELECT "+teamIdleColumns+" FROM team_idle_state WHERE team_id = ?", teamID)
	st := &TeamIdleState{TeamID: teamID}
	var idleSince, progress, escalated sql.NullTime
	err := row.Scan(&st.TeamID, &idleSince, &progress, &st.StalledWindows, &escalated, &st.EscalatedCount, &st.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return nil, fmt.Errorf("task: get team idle: %w", err)
	}
	if idleSince.Valid {
		st.IdleSince = idleSince.Time
	}
	if progress.Valid {
		st.LastProgressAt = progress.Time
	}
	if escalated.Valid {
		st.EscalatedAt = escalated.Time
	}
	return st, nil
}

// UpsertTeamIdle writes the idle judgement row.
func (s *Store) UpsertTeamIdle(ctx context.Context, st *TeamIdleState) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO team_idle_state (team_id, idle_since, last_progress_at, stalled_windows, escalated_at, escalated_count, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE idle_since = VALUES(idle_since), last_progress_at = VALUES(last_progress_at), stalled_windows = VALUES(stalled_windows), escalated_at = VALUES(escalated_at), escalated_count = VALUES(escalated_count), updated_at = VALUES(updated_at)`,
		st.TeamID, nullTime(st.IdleSince), nullTime(st.LastProgressAt), st.StalledWindows, nullTime(st.EscalatedAt), st.EscalatedCount, st.UpdatedAt)
	if err != nil {
		return fmt.Errorf("task: upsert team idle: %w", err)
	}
	return nil
}

// TeamIDs returns the teams known to the service (task board + loops).
func (s *Store) TeamIDs(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT tid FROM (SELECT team_id AS tid FROM tasks WHERE team_id <> '' UNION SELECT team_uid AS tid FROM loops WHERE team_uid <> '') u ORDER BY tid LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("task: team ids: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
