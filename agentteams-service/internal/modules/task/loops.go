package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Loop is a recurring iteration spec (work.loops).
type Loop struct {
	ID               string
	TeamUID          string
	ProjectUID       string
	Name             string
	Goal             string
	Trigger          json.RawMessage
	Status           string
	PauseSources     []string
	MaxIterations    int
	CurrentIteration int
	MaxHumanTouch    int
	HumanTouchUsed   int
	MinIntervalSec   int
	MaxIntervalSec   int
	Version          int64
	CreatedAt        time.Time
	UpdatedAt        time.Time
	// A2 (13/30 section 4): independent-plan identity and dispatch target.
	TaskID       string
	OwnerType    string
	OwnerID      string
	TargetKind   string
	TargetID     string
	TargetRoomID string
	SenderType   string
	SenderID     string
	Prompt       string
	// B25 (16 §4.9): workflow linkage — the project main instance and the
	// node the loop attaches to (node_key of the task node, task_id fallback).
	WorkflowInstanceID string
	WorkflowNodeKey    string
}

// ErrLoopNotFound marks a missing loop.
var ErrLoopNotFound = errors.New("task: loop not found")

const loopColumns = "id, COALESCE(team_uid,''), COALESCE(project_uid,''), name, goal, trigger_json, status, pause_sources_json, max_iterations, current_iteration, max_human_touch, human_touch_used, min_interval_seconds, max_interval_seconds, version, created_at, updated_at, COALESCE(task_id,''), COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(target_kind,''), COALESCE(target_id,''), COALESCE(target_room_id,''), COALESCE(sender_type,''), COALESCE(sender_id,''), COALESCE(prompt,''), COALESCE(workflow_instance_id,''), COALESCE(workflow_node_key,'')"

// ListLoops lists loops by project/team/status. When callerTeam/callerID are
// both non-empty the list is scoped A1-style (13/30 section 4.5): the caller
// only sees loops of its own team or loops it personally owns (independent
// plans, owner_id = principal). Admins pass empty values.
func (s *Store) ListLoops(ctx context.Context, projectUID, teamUID, status, callerTeam, callerID string, limit int) ([]*Loop, error) {
	q := "SELECT " + loopColumns + " FROM loops WHERE 1=1"
	args := []any{}
	if projectUID != "" {
		q += " AND project_uid = ?"
		args = append(args, projectUID)
	}
	if teamUID != "" {
		q += " AND team_uid = ?"
		args = append(args, teamUID)
	}
	if callerTeam != "" || callerID != "" {
		q += " AND (team_uid = ? OR owner_id = ?)"
		args = append(args, callerTeam, callerID)
	}
	if status != "" {
		q += " AND status = ?"
		args = append(args, status)
	}
	q += " ORDER BY updated_at DESC"
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	q += " LIMIT ?"
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("task: list loops: %w", err)
	}
	defer rows.Close()
	var out []*Loop
	for rows.Next() {
		l, err := scanLoop(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// GetLoop reads a loop by id or by name.
func (s *Store) GetLoop(ctx context.Context, idOrName string) (*Loop, error) {
	row := s.DB.QueryRowContext(ctx, "SELECT "+loopColumns+" FROM loops WHERE id = ? OR name = ? LIMIT 1", idOrName, idOrName)
	l, err := scanLoop(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrLoopNotFound
	}
	return l, err
}

func scanLoop(r rowScanner) (*Loop, error) {
	var l Loop
	var goal sql.NullString
	var trigger, pause []byte
	var maxIter, maxHuman, minI, maxI sql.NullInt64
	err := r.Scan(&l.ID, &l.TeamUID, &l.ProjectUID, &l.Name, &goal, &trigger, &l.Status, &pause, &maxIter, &l.CurrentIteration, &maxHuman, &l.HumanTouchUsed, &minI, &maxI, &l.Version, &l.CreatedAt, &l.UpdatedAt, &l.TaskID, &l.OwnerType, &l.OwnerID, &l.TargetKind, &l.TargetID, &l.TargetRoomID, &l.SenderType, &l.SenderID, &l.Prompt, &l.WorkflowInstanceID, &l.WorkflowNodeKey)
	if err != nil {
		return nil, err
	}
	l.Goal = goal.String
	l.Trigger = trigger
	if len(pause) > 0 {
		_ = json.Unmarshal(pause, &l.PauseSources)
	}
	l.MaxIterations = int(maxIter.Int64)
	l.MaxHumanTouch = int(maxHuman.Int64)
	l.MinIntervalSec = int(minI.Int64)
	l.MaxIntervalSec = int(maxI.Int64)
	return &l, nil
}
