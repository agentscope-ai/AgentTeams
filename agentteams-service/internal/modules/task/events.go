package task

import (
	"context"
	"fmt"
	"time"
)

// FeedEvent is one row of the task event feed.
type FeedEvent struct {
	EventID    string
	Seq        int64
	TaskID     string
	ProjectUID string
	Kind       string
	FromStatus string
	ToStatus   string
	ActorType  string
	ActorID    string
	Action     string
	CreatedAt  time.Time
}

// EventFeed returns task events newest-first with project/task filters.
// before and after are unix-second bounds on created_at (0 = unbounded).
func (s *Store) EventFeed(ctx context.Context, projectUID, taskID string, before, after int64, limit int) ([]FeedEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := "SELECT event_id, seq, task_id, project_uid, kind, COALESCE(from_status,''), to_status, COALESCE(actor_type,''), COALESCE(actor_id,''), COALESCE(action,''), created_at FROM task_events WHERE 1=1"
	args := []any{}
	if projectUID != "" {
		q += " AND project_uid = ?"
		args = append(args, projectUID)
	}
	if taskID != "" {
		q += " AND task_id = ?"
		args = append(args, taskID)
	}
	// Compare as UTC wall-clock strings: FROM_UNIXTIME renders in the
	// server session time zone (e.g. +08:00), skewing the window by the
	// offset while created_at stores UTC wall clock.
	if after > 0 {
		q += " AND created_at >= ?"
		args = append(args, time.Unix(after, 0).UTC().Format("2006-01-02 15:04:05"))
	}
	if before > 0 {
		q += " AND created_at <= ?"
		args = append(args, time.Unix(before, 0).UTC().Format("2006-01-02 15:04:05"))
	}
	q += " ORDER BY created_at DESC, seq DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("task: event feed: %w", err)
	}
	defer rows.Close()
	out := make([]FeedEvent, 0, limit)
	for rows.Next() {
		var e FeedEvent
		if err := rows.Scan(&e.EventID, &e.Seq, &e.TaskID, &e.ProjectUID, &e.Kind, &e.FromStatus, &e.ToStatus, &e.ActorType, &e.ActorID, &e.Action, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ProjectEventRow is one task_events row in write order. ID is the
// auto-increment primary key: the append-only ledger's stable,
// monotonic anchor, used as the project feed cursor (resume strictly
// after the presented id).
type ProjectEventRow struct {
	ID         int64
	Seq        int64
	TaskID     string
	Kind       string
	FromStatus string
	ToStatus   string
	ActorID    string
	Action     string
	CreatedAt  time.Time
}

// ProjectEventFeed returns one project's task events in write order
// (primary-key ascending), strictly after afterID (0 = from the start).
// limit is clamped to [1,200] like EventFeed.
func (s *Store) ProjectEventFeed(ctx context.Context, projectUID string, afterID int64, limit int) ([]ProjectEventRow, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := "SELECT id, seq, task_id, kind, COALESCE(from_status,''), to_status, COALESCE(actor_id,''), COALESCE(action,''), created_at FROM task_events WHERE project_uid = ? AND id > ? ORDER BY id ASC LIMIT ?"
	rows, err := s.DB.QueryContext(ctx, q, projectUID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("task: project event feed: %w", err)
	}
	defer rows.Close()
	out := make([]ProjectEventRow, 0, limit)
	for rows.Next() {
		var e ProjectEventRow
		if err := rows.Scan(&e.ID, &e.Seq, &e.TaskID, &e.Kind, &e.FromStatus, &e.ToStatus, &e.ActorID, &e.Action, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
