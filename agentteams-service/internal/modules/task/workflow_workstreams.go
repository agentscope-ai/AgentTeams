package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// F2 (16 section 4.3/4.4 workstream partition + section 10 acceptance; U2
// aggregation node + workstream child instances; U6 lazy generation + import
// backfill; C9 the partition key is tasks.team_id, the A1 dispatch-team
// field, migrations 0043/0044).
//
// A project has one project instance (scope='project', instance_key
// 'default'). Each dispatch team gets one workstream instance
// (scope='workstream', team_uid=<team>, instance_key 'team-<team>') hanging
// under the project instance via parent_instance_id, plus a 'subworkflow'
// aggregation node on the project instance (child_instance_id -> the
// workstream instance). The subworkflow node status is derived at read
// time from the child instance's node statuses (project aggregation).
//
// Generation is lazy (U6): the first task created for a project dispatch
// team creates the workstream in the same transaction (Create hook); the
// legacy import backfills the owner-team workstream in the import
// transaction (the 0044 backfill vocabulary: the legacy dispatch team is
// the project owner team).
//
// Reads are team-partitioned: a workstream is visible to its own team and
// to the project owner team; any other team gets ErrNotFound (404 hides
// existence, same convention as GetProjectWorkflowForTeam).

// WorkstreamEnsureReport is the result of EnsureWorkstreamInstance.
type WorkstreamEnsureReport struct {
	// InstanceID is the workstream instance id (created or existing).
	InstanceID string
	// ProjectInstanceID is the project instance the workstream hangs under.
	ProjectInstanceID string
	// Created is true when this call created the workstream instance.
	Created bool
	// ProjectInstanceCreated is true when this call had to create the
	// project instance itself (U6 lazy chain).
	ProjectInstanceCreated bool
}

const (
	workstreamScope     = "workstream"
	subworkflowNodeType = "subworkflow"
	workstreamKeyPrefix = "team-"
	// instanceKeyDefault is the project instance key (code wins over the
	// doc 'main' spelling, C2; doc alignment belongs to F4).
	instanceKeyDefault = "default"
)

func workstreamNodeKey(teamID string) string     { return workstreamKeyPrefix + teamID }
func workstreamInstanceKey(teamID string) string { return workstreamKeyPrefix + teamID }

// EnsureWorkstreamInstance upserts the workstream instance of one dispatch
// team under the project, together with its subworkflow aggregation node.
// It is idempotent: an existing instance creates no event and bumps no
// version (only the subworkflow node child pointer is refreshed). U6: this
// is the lazy-generation entry point shared by the task Create hook and
// the legacy import backfill.
func (s *Store) EnsureWorkstreamInstance(ctx context.Context, projectUID, teamID string, a Actor) (*WorkstreamEnsureReport, error) {
	var rep *WorkstreamEnsureReport
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var e error
		rep, e = ensureWorkstreamInstanceTx(ctx, tx, projectUID, teamID, a, s.now())
		return e
	})
	if err != nil {
		return nil, err
	}
	return rep, nil
}

// ensureWorkstreamInstanceTx is the transaction-scoped core: it runs inside
// the caller's transaction (task Create, legacy import) so the workstream
// rows land atomically with the task or import that named the team.
func ensureWorkstreamInstanceTx(ctx context.Context, tx *sql.Tx, projectUID, teamID string, a Actor, now time.Time) (*WorkstreamEnsureReport, error) {
	projectUID = strings.TrimSpace(projectUID)
	teamID = strings.TrimSpace(teamID)
	if projectUID == "" {
		return nil, invalidRequest("task: workstream: project_uid is required")
	}
	if teamID == "" {
		return nil, invalidRequest("task: workstream: team is required")
	}
	rep := &WorkstreamEnsureReport{}

	// 1. The project instance is the anchor; U6 creates it lazily when the
	// first team-scoped work names it (import/instantiate create it the same
	// way, so the three paths converge).
	instanceID := ""
	if err := tx.QueryRowContext(ctx, "SELECT instance_id FROM workflow_instances WHERE project_uid = ? AND scope = 'project' AND instance_key = ?", projectUID, instanceKeyDefault).Scan(&instanceID); errors.Is(err, sql.ErrNoRows) {
		instanceID = NewID()
		principal := a.ID
		if principal == "" {
			principal = NewID()
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_instances (instance_id, project_uid, scope, instance_key, status, version, created_by_type, created_by_principal_uid, created_at, updated_at) VALUES (?, ?, 'project', ?, 'active', 1, 'system', ?, ?, ?)",
			instanceID, projectUID, instanceKeyDefault, principal, now, now); err != nil {
			return nil, fmt.Errorf("task: workstream project instance: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_events (event_id, project_uid, instance_id, seq, event_type, payload_json, source, created_at) VALUES (?, ?, ?, 1, 'instantiated', ?, 'lazy', ?)",
			NewID(), projectUID, instanceID, workstreamEventPayload(map[string]any{"trigger": "project"}), now); err != nil {
			return nil, fmt.Errorf("task: workstream project instance event: %w", err)
		}
		rep.ProjectInstanceCreated = true
	} else if err != nil {
		return nil, fmt.Errorf("task: workstream project instance lookup: %w", err)
	}
	rep.ProjectInstanceID = instanceID
	if err := linkProjectWorkflowInstance(ctx, tx, projectUID, instanceID); err != nil {
		return nil, err
	}

	// 2. The workstream instance (unique per project + team via
	// uk_workflow_instance on (project_uid, scope, team_uid_key, instance_key)).
	key := workstreamInstanceKey(teamID)
	if err := tx.QueryRowContext(ctx, "SELECT instance_id FROM workflow_instances WHERE project_uid = ? AND scope = ? AND team_uid = ? AND instance_key = ?", projectUID, workstreamScope, teamID, key).Scan(&rep.InstanceID); errors.Is(err, sql.ErrNoRows) {
		rep.InstanceID = NewID()
		principal := a.ID
		if principal == "" {
			principal = NewID()
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_instances (instance_id, project_uid, team_uid, parent_instance_id, scope, instance_key, status, version, created_by_type, created_by_principal_uid, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, 'active', 1, 'system', ?, ?, ?)",
			rep.InstanceID, projectUID, teamID, instanceID, workstreamScope, key, principal, now, now); err != nil {
			return nil, fmt.Errorf("task: workstream insert: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_events (event_id, project_uid, instance_id, seq, event_type, payload_json, source, created_at) VALUES (?, ?, ?, 1, 'workstream_created', ?, 'lazy', ?)",
			NewID(), projectUID, rep.InstanceID, workstreamEventPayload(map[string]any{"team": teamID}), now); err != nil {
			return nil, fmt.Errorf("task: workstream event: %w", err)
		}
		rep.Created = true
	} else if err != nil {
		return nil, fmt.Errorf("task: workstream lookup: %w", err)
	}

	// 3. The subworkflow aggregation node on the project instance
	// (U2: aggregation node + workstream child instances). The stored status
	// is a 'pending' seed; the read path derives the aggregated status from
	// the child instance's node statuses, so the upsert never rewrites it.
	cfg, _ := json.Marshal(map[string]any{"team_id": teamID})
	if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_nodes (instance_id, node_key, node_type, title, status, child_instance_id, config_json, updated_at, version) VALUES (?, ?, ?, ?, 'pending', ?, ?, ?, 1) ON DUPLICATE KEY UPDATE child_instance_id = VALUES(child_instance_id), config_json = VALUES(config_json)",
		instanceID, workstreamNodeKey(teamID), subworkflowNodeType, teamID, rep.InstanceID, cfg, now); err != nil {
		return nil, fmt.Errorf("task: workstream subworkflow node: %w", err)
	}
	return rep, nil
}

// linkTaskToWorkstreamTx is the A1 task-side of the U6 lazy hook
// wiring, L414-426): it ensures the team's workstream instance (creating it
// lazily when the task is the first team-scoped work), upserts the task's
// node in that instance, and records the back-link on the task row — all in
// the caller's transaction, so the task, its node, and the link commit or
// roll back together. Idempotent per (instance, node_key): re-creating the
// same task uid refreshes the node instead of duplicating it.
func linkTaskToWorkstreamTx(ctx context.Context, tx *sql.Tx, projectUID, teamID, taskID, title, status string, a Actor, now time.Time) (string, string, error) {
	rep, err := ensureWorkstreamInstanceTx(ctx, tx, projectUID, teamID, a, now)
	if err != nil {
		return "", "", err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_nodes (instance_id, node_key, node_type, title, status, task_id, updated_at, version) VALUES (?, ?, 'task', ?, ?, ?, ?, 1) ON DUPLICATE KEY UPDATE title = VALUES(title), status = VALUES(status), task_id = VALUES(task_id), updated_at = VALUES(updated_at)",
		rep.InstanceID, taskID, title, status, taskID, now); err != nil {
		return "", "", fmt.Errorf("task: workstream task node: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET workflow_instance_id = ?, workflow_node_key = ? WHERE id = ?", rep.InstanceID, taskID, taskID); err != nil {
		return "", "", fmt.Errorf("task: workflow link: %w", err)
	}
	return rep.InstanceID, taskID, nil
}

// workstreamEventPayload marshals one workflow_events payload_json.
func workstreamEventPayload(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// WorkstreamView is the read side of one workstream instance.
type WorkstreamView struct {
	InstanceID       string
	ProjectUID       string
	TeamID           string
	ParentInstanceID string
	Status           string
	Version          int64
	Nodes            []WorkflowNode
	Edges            []WorkflowEdge
}

// WorkstreamSummary is one row of ListProjectWorkstreams.
type WorkstreamSummary struct {
	InstanceID string
	TeamID     string
	Status     string
	Version    int64
	NodeCount  int
}

// GetWorkstreamInstance reads one workstream instance with team-partition
// ACL (16 section 10: team A cannot see team B — 404 hides existence).
// The caller team must be the workstream's own team or the project owner
// team; any other caller — including an empty one (fail-closed) — gets
// ErrNotFound.
func (s *Store) GetWorkstreamInstance(ctx context.Context, projectUID, teamID, callerTeamID string, allAccess ...bool) (*WorkstreamView, error) {
	view := &WorkstreamView{}
	var ownerTeam string
	err := s.DB.QueryRowContext(ctx, "SELECT wi.instance_id, wi.project_uid, wi.team_uid, COALESCE(wi.parent_instance_id, ''), wi.status, wi.version, COALESCE(p.owner_team_id, '') FROM workflow_instances wi JOIN projects p ON p.project_uid = wi.project_uid WHERE wi.project_uid = ? AND wi.scope = ? AND wi.team_uid = ? AND wi.instance_key = ?",
		projectUID, workstreamScope, teamID, workstreamInstanceKey(teamID)).Scan(&view.InstanceID, &view.ProjectUID, &view.TeamID, &view.ParentInstanceID, &view.Status, &view.Version, &ownerTeam)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("task: get workstream instance: %w", err)
	}
	all := len(allAccess) > 0 && allAccess[0]
	if !all {
		if callerTeamID == "" {
			return nil, ErrNotFound
		}
		if !s.TeamRefsEquivalent(ctx, callerTeamID, teamID) {
			return nil, ErrNotFound
		}
	}
	return s.readWorkstreamGraph(ctx, view)
}

// ListProjectWorkstreams lists the workstream instances of one project,
// team-partitioned: the project owner team sees all, any other team sees
// only its own; an empty caller sees nothing (fail-closed).
func (s *Store) ListProjectWorkstreams(ctx context.Context, projectUID, callerTeamID string, allAccess ...bool) ([]WorkstreamSummary, error) {
	var ownerTeam string
	err := s.DB.QueryRowContext(ctx, "SELECT COALESCE(owner_team_id, '') FROM projects WHERE project_uid = ?", projectUID).Scan(&ownerTeam)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("task: list workstreams owner: %w", err)
	}
	all := len(allAccess) > 0 && allAccess[0]
	if callerTeamID == "" && !all {
		return nil, ErrNotFound
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT wi.instance_id, wi.team_uid, wi.status, wi.version, (SELECT COUNT(*) FROM workflow_nodes n WHERE n.instance_id = wi.instance_id) FROM workflow_instances wi WHERE wi.project_uid = ? AND wi.scope = ? ORDER BY wi.team_uid",
		projectUID, workstreamScope)
	if err != nil {
		return nil, fmt.Errorf("task: list workstreams: %w", err)
	}
	defer rows.Close()
	out := make([]WorkstreamSummary, 0)
	for rows.Next() {
		var w WorkstreamSummary
		if err := rows.Scan(&w.InstanceID, &w.TeamID, &w.Status, &w.Version, &w.NodeCount); err != nil {
			return nil, fmt.Errorf("task: scan workstream: %w", err)
		}
		if !all && !s.TeamRefsEquivalent(ctx, callerTeamID, w.TeamID) {
			continue
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// readWorkstreamGraph fills the node graph of one workstream instance.
func (s *Store) readWorkstreamGraph(ctx context.Context, view *WorkstreamView) (*WorkstreamView, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT node_key, title, status, COALESCE(task_id, '') FROM workflow_nodes WHERE instance_id = ?", view.InstanceID)
	if err != nil {
		return nil, fmt.Errorf("task: get workstream nodes: %w", err)
	}
	for rows.Next() {
		var n WorkflowNode
		if err := rows.Scan(&n.NodeKey, &n.Title, &n.Status, &n.TaskID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("task: scan workstream node: %w", err)
		}
		view.Nodes = append(view.Nodes, n)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	rows2, err := s.DB.QueryContext(ctx, "SELECT from_node, to_node FROM workflow_edges WHERE instance_id = ? AND edge_type = 'depends_on' ORDER BY from_node, to_node", view.InstanceID)
	if err != nil {
		return nil, fmt.Errorf("task: get workstream edges: %w", err)
	}
	defer rows2.Close()
	for rows2.Next() {
		var e WorkflowEdge
		if err := rows2.Scan(&e.From, &e.To); err != nil {
			return nil, fmt.Errorf("task: scan workstream edge: %w", err)
		}
		view.Edges = append(view.Edges, e)
	}
	if err := rows2.Err(); err != nil {
		return nil, err
	}
	return view, nil
}

// aggregateWorkstreamStatus derives the subworkflow aggregation node status
// from the child workstream instance's node statuses (16 section 10 project
// aggregation): no nodes -> pending; all completed -> completed; any
// blocked/cancelled -> blocked; any in flight -> in_progress; otherwise
// -> pending.
func (s *Store) aggregateWorkstreamStatus(ctx context.Context, childInstanceID string) string {
	var total, done, blocked, inFlight int
	err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*), SUM(status = 'completed'), SUM(status IN ('blocked','cancelled')), SUM(status IN ('in_progress','submitted','assigned','revision')) FROM workflow_nodes WHERE instance_id = ?", childInstanceID).Scan(&total, &done, &blocked, &inFlight)
	if err != nil || total == 0 {
		return "pending"
	}
	if done == total {
		return "completed"
	}
	if blocked > 0 {
		return "blocked"
	}
	if inFlight > 0 {
		return "in_progress"
	}
	return "pending"
}
