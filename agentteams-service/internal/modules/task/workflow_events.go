// F1 (DAG-DESIGN-FINAL section 5): the workflow event timeline API
// (16 section 6: the event timeline is paginated by the instance's seq).
// work.workflow_events is append-only with UNIQUE (instance_id, seq), so
// keyset pagination on seq is stable under concurrent appends.
package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// WorkflowEvent is one row of work.workflow_events as served by the
// timeline API.
type WorkflowEvent struct {
	EventID     string          `json:"event_id"`
	Seq         int64           `json:"seq"`
	EventType   string          `json:"event_type"`
	NodeKey     string          `json:"node_key,omitempty"`
	FromStatus  string          `json:"from_status,omitempty"`
	ToStatus    string          `json:"to_status,omitempty"`
	ActorType   string          `json:"actor_type,omitempty"`
	ActorID     string          `json:"actor_id,omitempty"`
	TaskEventID *int64          `json:"task_event_id,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	Source      string          `json:"source,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
}

const (
	defaultWorkflowEventLimit = 50
	maxWorkflowEventLimit     = 200
)

// ListWorkflowEvents returns one project's default workflow instance event
// timeline, keyset-paginated: seq > cursorSeq, ascending, bounded.
// teamUID non-empty enforces the team partition (16 section 6: a project
// owned by another team is a 404, hiding existence).
func (s *Store) ListWorkflowEvents(ctx context.Context, projectUID, teamUID string, cursorSeq int64, limit int) ([]WorkflowEvent, error) {
	if limit <= 0 {
		limit = defaultWorkflowEventLimit
	}
	if limit > maxWorkflowEventLimit {
		limit = maxWorkflowEventLimit
	}
	instanceID, err := s.workflowInstanceForRead(ctx, projectUID, teamUID)
	if err != nil {
		return nil, err
	}
	return s.listInstanceEvents(ctx, instanceID, cursorSeq, limit)
}

// listInstanceEvents is the shared keyset reader for one workflow instance's
// append-only event log (project default or workstream instance).
func (s *Store) listInstanceEvents(ctx context.Context, instanceID string, cursorSeq int64, limit int) ([]WorkflowEvent, error) {
	rows, err := s.DB.QueryContext(ctx,
		"SELECT event_id, seq, event_type, COALESCE(node_key, ''), COALESCE(from_status, ''), COALESCE(to_status, ''), COALESCE(actor_type, ''), COALESCE(actor_id, ''), task_event_id, COALESCE(payload_json, ''), COALESCE(source, ''), created_at FROM workflow_events WHERE instance_id = ? AND seq > ? ORDER BY seq LIMIT ?",
		instanceID, cursorSeq, limit)
	if err != nil {
		return nil, fmt.Errorf("task: list workflow events: %w", err)
	}
	defer rows.Close()
	out := make([]WorkflowEvent, 0, limit)
	for rows.Next() {
		var ev WorkflowEvent
		var payload string
		if err := rows.Scan(&ev.EventID, &ev.Seq, &ev.EventType, &ev.NodeKey, &ev.FromStatus, &ev.ToStatus, &ev.ActorType, &ev.ActorID, &ev.TaskEventID, &payload, &ev.Source, &ev.CreatedAt); err != nil {
			return nil, fmt.Errorf("task: scan workflow event: %w", err)
		}
		if payload != "" {
			ev.Payload = json.RawMessage(payload)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// workstreamInstanceForRead resolves one workstream instance with the
// team-partition ACL of GetWorkstreamInstance (16 section 10: cross-team
// reads are 404, hiding existence): the caller must be the workstream's own
// team or the project owner team; an empty caller is fail-closed.
func (s *Store) workstreamInstanceForRead(ctx context.Context, projectUID, teamID, callerTeamID string, allAccess ...bool) (string, error) {
	var instanceID, ownerTeam string
	err := s.DB.QueryRowContext(ctx,
		"SELECT wi.instance_id, COALESCE(p.owner_team_id, '') FROM workflow_instances wi JOIN projects p ON p.project_uid = wi.project_uid WHERE wi.project_uid = ? AND wi.scope = ? AND wi.team_uid = ? AND wi.instance_key = ?",
		projectUID, workstreamScope, teamID, workstreamInstanceKey(teamID)).Scan(&instanceID, &ownerTeam)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("task: resolve workstream instance: %w", err)
	}
	all := len(allAccess) > 0 && allAccess[0]
	if !all {
		if callerTeamID == "" {
			return "", ErrNotFound
		}
		if !s.TeamRefsEquivalent(ctx, callerTeamID, teamID) {
			return "", ErrNotFound
		}
	}
	return instanceID, nil
}

// ListWorkstreamEvents returns one workstream instance's event timeline,
// keyset-paginated like ListWorkflowEvents (16 section 6), with the same
// team-partition ACL as GetWorkstreamInstance (16 section 10).
func (s *Store) ListWorkstreamEvents(ctx context.Context, projectUID, teamID, callerTeamID string, cursorSeq int64, limit int, allAccess ...bool) ([]WorkflowEvent, error) {
	if limit <= 0 {
		limit = defaultWorkflowEventLimit
	}
	if limit > maxWorkflowEventLimit {
		limit = maxWorkflowEventLimit
	}
	instanceID, err := s.workstreamInstanceForRead(ctx, projectUID, teamID, callerTeamID, allAccess...)
	if err != nil {
		return nil, err
	}
	return s.listInstanceEvents(ctx, instanceID, cursorSeq, limit)
}
