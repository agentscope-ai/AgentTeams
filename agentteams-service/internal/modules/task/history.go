package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ProjectHistorySnapshot is one project lifecycle state capture.
// Written by the task module on project lifecycle events (create/update/delete).
// The controller history endpoint reads from this table via the service-plane
// read API (C① new feature, PROJECT-P1-HISTORY-20261209.md).
type ProjectHistorySnapshot struct {
	SnapshotID  int64
	ProjectUID  string
	EventType   string
	ActorType   string
	ActorID     string
	State       map[string]any
	Detail      map[string]any
	CreatedAt   time.Time
}

// ErrHistoryNotFound marks a missing history snapshot.
var ErrHistoryNotFound = errors.New("task: history snapshot not found")

// RecordProjectHistory writes one history snapshot inside the caller's
// business transaction (commits or rolls back with the mutation).
func (s *Store) RecordProjectHistory(ctx context.Context, tx *sql.Tx, projectUID string, eventType string, a Actor, state map[string]any, detail map[string]any) error {
	if projectUID == "" || eventType == "" {
		return invalidRequest("task: record history: project_uid and event_type are required")
	}
	stateJSON, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("task: record history: marshal state: %w", err)
	}
	var detailJSON []byte
	if detail != nil {
		detailJSON, err = json.Marshal(detail)
		if err != nil {
			return fmt.Errorf("task: record history: marshal detail: %w", err)
		}
	}
	now := s.now()
	_, err = tx.ExecContext(ctx,
		"INSERT INTO project_history_snapshots (project_uid, event_type, actor_type, actor_id, state_json, detail_json, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
		projectUID, eventType, a.Type, a.ID, string(stateJSON), nullableJSON(detailJSON), now,
	)
	if err != nil {
		return fmt.Errorf("task: record history %q/%q: %w", projectUID, eventType, err)
	}
	return nil
}

// ListProjectHistory reads all history snapshots for a project (newest first).
func (s *Store) ListProjectHistory(ctx context.Context, projectUID string) ([]*ProjectHistorySnapshot, error) {
	rows, err := s.DB.QueryContext(ctx,
		"SELECT snapshot_id, project_uid, event_type, actor_type, actor_id, state_json, detail_json, created_at FROM project_history_snapshots WHERE project_uid = ? ORDER BY created_at DESC",
		projectUID,
	)
	if err != nil {
		return nil, fmt.Errorf("task: list history %q: %w", projectUID, err)
	}
	defer rows.Close()

	var snapshots []*ProjectHistorySnapshot
	for rows.Next() {
		var snap ProjectHistorySnapshot
		var stateRaw, detailRaw []byte
		if err := rows.Scan(&snap.SnapshotID, &snap.ProjectUID, &snap.EventType, &snap.ActorType, &snap.ActorID, &stateRaw, &detailRaw, &snap.CreatedAt); err != nil {
			return nil, fmt.Errorf("task: scan history: %w", err)
		}
		if len(stateRaw) > 0 {
			_ = json.Unmarshal(stateRaw, &snap.State)
		}
		if len(detailRaw) > 0 && string(detailRaw) != "null" {
			_ = json.Unmarshal(detailRaw, &snap.Detail)
		}
		snapshots = append(snapshots, &snap)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("task: list history rows: %w", err)
	}
	return snapshots, nil
}

// recordProjectHistoryInline serializes the project state and writes one
// history snapshot inside the caller's transaction. Used by lifecycle paths
// (create/update/delete) that already hold a *sql.Tx.
func (s *Store) recordProjectHistoryInline(ctx context.Context, tx *sql.Tx, p *Project, a Actor, eventType string, now time.Time) error {
	state := map[string]any{
		"project_uid":   p.UID,
		"project_key":   p.Key,
		"name":          p.Name,
		"status":        p.Status,
		"owner_scope":   p.OwnerScope,
		"owner_team_id": p.OwnerTeamID,
		"version":       p.Version,
		"created_at":    p.CreatedAt.Format(time.RFC3339Nano),
		"updated_at":    p.UpdatedAt.Format(time.RFC3339Nano),
	}
	if p.Metadata != nil {
		state["metadata"] = p.Metadata
	}
	return s.RecordProjectHistory(ctx, tx, p.UID, eventType, a, state, nil)
}

// nullableJSON returns NULL for nil input, else the raw JSON bytes.
func nullableJSON(b []byte) any {
	if b == nil || len(b) == 0 {
		return nil
	}
	return string(b)
}
