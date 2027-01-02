package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// WorkflowImportReport is the reconciliation result of one import.
type WorkflowImportReport struct {
	// ProjectUID is the converged uid of the projects row this import
	// landed on (F-D): when a dual-write pair converges on a row owned by
	// an earlier import identity, this is that earlier uid, not the caller
	// uid. Instances, nodes, and events below reference it.
	ProjectUID      string
	InstanceID      string
	InstanceCreated bool
	Tasks           int
	Nodes           int
	Edges           int
	Skipped         int
	// WorkstreamCreated is true when this import backfilled the
	// owner-team workstream instance (F2 U6).
	WorkstreamCreated bool
}

var legacyStatusToState = map[string]State{
	"pending":     StatePlanned,
	"delegated":   StateAssigned,
	"assigned":    StateAssigned,
	"in_progress": StateInProgress,
	"submitted":   StateSubmitted,
	"completed":   StateCompleted,
	"revision":    StateRevision,
	"blocked":     StateBlocked,
	"cancelled":   StateCancelled,
}

// MapLegacyStatus maps a legacy project-task status to the nine-state model.
func MapLegacyStatus(s string) State {
	if st, ok := legacyStatusToState[strings.ToLower(strings.TrimSpace(s))]; ok {
		return st
	}
	return StatePlanned
}

// ImportProjectWorkflow imports a legacy project meta (tasks and depends_on)
// into work.projects/work.workflow_* and is safe to call on every meta write
// (the dual-write primitive). It is idempotent: the instance is created
// once, nodes/edges are upserted, and stale dependency edges are removed.
// The input is the decoded project meta JSON.
//
// It is the single owner of the projects row for legacy imports (F-A): the
// ownership tuple comes from legacyOwnerScope (meta team field), shared with
// the tasks phase, so one import never writes two rows with contradictory
// scopes for the same key. A dual-write pair converges on the existing row
// and logs a kept_live conflict instead of hard-failing (F-B, task/v1 design
// §V10), and the report carries the converged uid (F-D).
func (s *Store) ImportProjectWorkflow(ctx context.Context, projectUID string, legacy map[string]any, a Actor) (*WorkflowImportReport, error) {
	return s.importProjectWorkflow(ctx, projectUID, legacy, a, "", "workflow.sync")
}

func (s *Store) importProjectWorkflow(ctx context.Context, projectUID string, legacy map[string]any, a Actor, batchID, auditAction string) (*WorkflowImportReport, error) {
	if strings.TrimSpace(projectUID) == "" {
		return nil, invalidRequest("task: import workflow: project_uid is required")
	}
	rep := &WorkflowImportReport{}
	attr := s.legacyProjectAttribution(ctx, legacy)
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		projectKey := legacyProjectKey(legacy)
		if projectKey == "" {
			return invalidRequest("task: import workflow: project_id or title is required")
		}
		title := fallback(metaString(legacy, "title"), projectKey)
		ownerScope, ownerTeamID := legacyOwnerScope(legacy)
		uid, err := s.ensureProjectRow(ctx, tx, projectUID, projectKey, title, ownerScope, ownerTeamID, batchID, attr, now)
		if err != nil {
			return err
		}
		rep.ProjectUID = uid
		// 13/28 §7.6: source_room_id is provenance, never a project_rooms
		// binding. Keep the first writer (app-level immutability).
		if origin := normalizeLegacyRoomID(metaString(legacy, "source_room_id")); origin != "" {
			if _, err := tx.ExecContext(ctx, "UPDATE projects SET origin_room_id = CASE WHEN origin_room_id IS NULL OR origin_room_id = '' THEN ? ELSE origin_room_id END, updated_at = ? WHERE project_uid = ?", origin, now, uid); err != nil {
				return fmt.Errorf("task: import project origin room: %w", err)
			}
		}

		instanceID := ""
		err = tx.QueryRowContext(ctx, "SELECT instance_id FROM workflow_instances WHERE project_uid = ? AND scope = 'project' AND instance_key = 'default'", uid).Scan(&instanceID)
		if errors.Is(err, sql.ErrNoRows) {
			instanceID = NewID()
			principal := a.ID
			if principal == "" {
				principal = NewID()
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_instances (instance_id, project_uid, scope, instance_key, status, version, created_by_type, created_by_principal_uid, created_at, updated_at) VALUES (?, ?, 'project', 'default', 'active', 1, 'system', ?, ?, ?)",
				instanceID, uid, principal, now, now); err != nil {
				return fmt.Errorf("task: import workflow instance: %w", err)
			}
			rep.InstanceCreated = true
		} else if err != nil {
			return fmt.Errorf("task: import workflow instance lookup: %w", err)
		}
		rep.InstanceID = instanceID

		if err := linkProjectWorkflowInstance(ctx, tx, uid, instanceID); err != nil {
			return err
		}

		if err := s.syncLegacyProjectFields(ctx, tx, uid, legacy, now); err != nil {
			return err
		}

		// Graph selection mirrors the file-mode renderer (buildWorkflow):
		// loop plans render loop.tasks, otherwise project tasks (C8).
		graphTasks := legacyGraphTasks(legacy)
		seen := map[string]bool{}
		for i, lt := range graphTasks {
			id := metaString(lt, "task_id")
			if id == "" {
				rep.Skipped++
				continue
			}
			seen[id] = true
			rep.Tasks++
			status := MapLegacyStatus(metaString(lt, "status"))
			// config_json carries the raw legacy status (next/interrupts
			// reason about raw statuses: "pending"/"delegated" are NOT next
			// candidates even though they map to planned/assigned), the
			// parent link (C8: parents never enter next) and the array
			// position (the reference iterates tasks[] in array order).
			cfg, _ := json.Marshal(map[string]any{
				"legacy_status":  metaString(lt, "status"),
				"assigned_to":    metaString(lt, "assigned_to"),
				"parent_task_id": metaString(lt, "parent_task_id"),
				"position":       i,
			})
			if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_nodes (instance_id, node_key, node_type, title, status, task_id, config_json, updated_at, version) VALUES (?, ?, 'task', ?, ?, ?, ?, ?, 1) ON DUPLICATE KEY UPDATE title = VALUES(title), status = VALUES(status), task_id = VALUES(task_id), config_json = VALUES(config_json), updated_at = VALUES(updated_at), version = version + 1",
				instanceID, id, fallback(metaString(lt, "title"), id), string(status), id, cfg, now); err != nil {
				return fmt.Errorf("task: import workflow node %q: %w", id, err)
			}
			rep.Nodes++
		}

		if _, err := tx.ExecContext(ctx, "DELETE FROM workflow_edges WHERE instance_id = ? AND edge_type = 'depends_on'", instanceID); err != nil {
			return fmt.Errorf("task: import workflow clear edges: %w", err)
		}
		for _, lt := range graphTasks {
			id := metaString(lt, "task_id")
			if id == "" || !seen[id] {
				continue
			}
			for _, dep := range metaStrings(lt, "depends_on") {
				if dep == "" || !seen[dep] {
					rep.Skipped++
					continue
				}
				if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_edges (instance_id, from_node, to_node, edge_type) VALUES (?, ?, ?, 'depends_on') ON DUPLICATE KEY UPDATE edge_type = VALUES(edge_type)",
					instanceID, dep, id); err != nil {
					return fmt.Errorf("task: import workflow edge %q->%q: %w", dep, id, err)
				}
				rep.Edges++
			}
		}

		// F2 (U6 import backfill): the legacy dispatch team is the project
		// owner team (0044 backfill vocabulary); backfill its workstream
		// instance + subworkflow aggregation node in the same transaction.
		var ownerTeam string
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(owner_team_id, '') FROM projects WHERE project_uid = ?", uid).Scan(&ownerTeam); err != nil {
			return fmt.Errorf("task: import workflow owner team: %w", err)
		}
		if ownerTeam != "" {
			wsRep, err := ensureWorkstreamInstanceTx(ctx, tx, uid, ownerTeam, a, now)
			if err != nil {
				return err
			}
			if wsRep.Created {
				rep.WorkstreamCreated = true
			}
		}

		if rep.InstanceCreated {
			payload, _ := json.Marshal(rep)
			if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_events (event_id, project_uid, instance_id, seq, event_type, payload_json, source, created_at) VALUES (?, ?, ?, 1, 'imported', ?, 'imported', ?)",
				NewID(), uid, instanceID, payload, now); err != nil {
				return fmt.Errorf("task: import workflow event: %w", err)
			}
		}
		if auditAction != "" {
			return auditRecordResource(ctx, tx, a, auditAction, rep.ProjectUID, "", nil, now)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rep, nil
}

// WorkflowView is the read side of one project workflow instance.
type WorkflowView struct {
	InstanceID string
	// Status is the workflow instance lifecycle status (pause/resume
	// own it); it mirrors the project status via the legacy sync.
	Status string
	// Version is the workflow_instances version counter, exposed so
	// service-backed readers can anchor consistency checks the same
	// way the legacy meta path anchors on the object ETag.
	Version int64

	// F1: the project-level fields the five-tuple projection reports
	// (the file-mode top-level response fields).
	ProjectID     string // legacy project_id (projects.project_key)
	Title         string // projects.name
	ProjectStatus string // projects.status
	PlanType      string // "loop" for loop plans
	TeamID        string
	Mode          string
	PauseReason   string
	Source        string

	// F1: the five-tuple (nodes/edges/next/interrupts/values), computed
	// by ProjectWorkflowView to be field-for-field equal to the file-mode
	// renderer on the fixed sample set (freshness fields excluded).
	Next       []string
	Interrupts []WorkflowInterrupt
	Values     *WorkflowValues
	WfNodes    []WorkflowViewNode
	WfEdges    []WorkflowViewEdge

	Nodes []WorkflowNode
	Edges []WorkflowEdge
}

// WorkflowNode is one workflow node row.
type WorkflowNode struct {
	NodeKey string
	Title   string
	Status  string
	TaskID  string
}

// WorkflowEdge is one dependency edge.
type WorkflowEdge struct {
	From string
	To   string
}

// GetProjectWorkflow reads the project workflow instance, the node graph
// and the F1 five-tuple projection (next/interrupts/values computed by
// ProjectWorkflowView from the node facts, project row and loop row).
func (s *Store) GetProjectWorkflow(ctx context.Context, projectUID string) (*WorkflowView, error) {
	view := &WorkflowView{}
	err := s.DB.QueryRowContext(ctx, "SELECT instance_id, status, version FROM workflow_instances WHERE project_uid = ? AND scope = 'project' AND instance_key = 'default'", projectUID).Scan(&view.InstanceID, &view.Status, &view.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("task: get workflow instance: %w", err)
	}
	return s.readProjectWorkflow(ctx, projectUID, view)
}

// GetProjectWorkflowForTeam is the team-scoped read (16 section 6: team A
// cannot see team B): a project owned by another team is not found (404
// hides existence). teamUID empty falls back to GetProjectWorkflow.
func (s *Store) GetProjectWorkflowForTeam(ctx context.Context, projectUID, teamUID string) (*WorkflowView, error) {
	if teamUID == "" {
		return s.GetProjectWorkflow(ctx, projectUID)
	}
	instanceID, err := s.workflowInstanceForRead(ctx, projectUID, teamUID)
	if err != nil {
		return nil, err
	}
	view := &WorkflowView{InstanceID: instanceID}
	if err := s.DB.QueryRowContext(ctx, "SELECT status, version FROM workflow_instances WHERE instance_id = ?", instanceID).Scan(&view.Status, &view.Version); err != nil {
		return nil, fmt.Errorf("task: get team workflow instance: %w", err)
	}
	return s.readProjectWorkflow(ctx, projectUID, view)
}

// workflowInstanceForRead resolves the default project workflow instance
// and applies the team partition (cross-team reads return ErrNotFound).
func (s *Store) workflowInstanceForRead(ctx context.Context, projectUID, teamUID string) (string, error) {
	var instanceID, ownerTeam string
	err := s.DB.QueryRowContext(ctx, "SELECT wi.instance_id, COALESCE(p.owner_team_id, '') FROM workflow_instances wi JOIN projects p ON p.project_uid = wi.project_uid WHERE wi.project_uid = ? AND wi.scope = 'project' AND wi.instance_key = 'default'", projectUID).Scan(&instanceID, &ownerTeam)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("task: resolve workflow instance: %w", err)
	}
	if teamUID != "" && ownerTeam != "" && !s.TeamRefsEquivalent(ctx, ownerTeam, teamUID) {
		return "", ErrNotFound
	}
	return instanceID, nil
}

// readProjectWorkflow fills the node graph and five-tuple for an already
// resolved instance.
func (s *Store) readProjectWorkflow(ctx context.Context, projectUID string, view *WorkflowView) (*WorkflowView, error) {
	facts := WorkflowViewFacts{}
	rows, err := s.DB.QueryContext(ctx, "SELECT node_key, title, status, COALESCE(task_id, ''), COALESCE(config_json, ''), COALESCE(node_type, 'task'), COALESCE(child_instance_id, '') FROM workflow_nodes WHERE instance_id = ?", view.InstanceID)
	if err != nil {
		return nil, fmt.Errorf("task: get workflow nodes: %w", err)
	}
	type nodeRow struct {
		f        viewNodeFacts
		position int
	}
	var nodeRows []nodeRow
	for rows.Next() {
		var n WorkflowNode
		var config, nodeType, childID string
		if err := rows.Scan(&n.NodeKey, &n.Title, &n.Status, &n.TaskID, &config, &nodeType, &childID); err != nil {
			return nil, fmt.Errorf("task: scan workflow node: %w", err)
		}
		if nodeType == subworkflowNodeType && childID != "" {
			// F2 aggregation: derive the workstream node status from the
			// child instance's node statuses (16 section 10).
			n.Status = s.aggregateWorkstreamStatus(ctx, childID)
		}
		view.Nodes = append(view.Nodes, n)
		nf := viewNodeFacts{NodeKey: n.NodeKey, Title: n.Title, State: n.Status}
		if config != "" {
			var cfg map[string]any
			if err := json.Unmarshal([]byte(config), &cfg); err == nil {
				if v, ok := cfg["legacy_status"].(string); ok {
					nf.LegacyStatus = v
				}
				if v, ok := cfg["assigned_to"].(string); ok {
					nf.Assignee = v
				}
				if v, ok := cfg["parent_task_id"].(string); ok {
					nf.ParentTaskID = v
				}
			}
		}
		position := 0
		if config != "" {
			var cfg map[string]any
			if err := json.Unmarshal([]byte(config), &cfg); err == nil {
				if v, ok := cfg["position"].(float64); ok {
					position = int(v)
				}
			}
		}
		nodeRows = append(nodeRows, nodeRow{f: nf, position: position})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	// The reference iterates tasks[] in array order; position preserves it
	// (nodes without a recorded position sort after, by node_key).
	sort.SliceStable(nodeRows, func(i, j int) bool {
		if nodeRows[i].position != nodeRows[j].position {
			return nodeRows[i].position < nodeRows[j].position
		}
		return nodeRows[i].f.NodeKey < nodeRows[j].f.NodeKey
	})
	for _, nr := range nodeRows {
		facts.Nodes = append(facts.Nodes, nr.f)
	}
	rows2, err := s.DB.QueryContext(ctx, "SELECT from_node, to_node FROM workflow_edges WHERE instance_id = ? AND edge_type = 'depends_on' ORDER BY from_node, to_node", view.InstanceID)
	if err != nil {
		return nil, fmt.Errorf("task: get workflow edges: %w", err)
	}
	defer rows2.Close()
	for rows2.Next() {
		var e WorkflowEdge
		if err := rows2.Scan(&e.From, &e.To); err != nil {
			return nil, fmt.Errorf("task: scan workflow edge: %w", err)
		}
		view.Edges = append(view.Edges, e)
		facts.Edges = append(facts.Edges, WorkflowViewEdge{Source: e.From, Target: e.To})
	}
	if err := rows2.Err(); err != nil {
		return nil, err
	}
	var metadata string
	if err := s.DB.QueryRowContext(ctx, "SELECT project_key, name, status, COALESCE(metadata_json, '') FROM projects WHERE project_uid = ?", projectUID).Scan(&facts.ProjectKey, &facts.Title, &facts.Status, &metadata); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("task: get workflow project row: %w", err)
	}
	if metadata != "" {
		var meta map[string]any
		if err := json.Unmarshal([]byte(metadata), &meta); err == nil {
			if v, ok := meta["plan_type"].(string); ok {
				facts.PlanType = v
			}
			if v, ok := meta["team_id"].(string); ok {
				facts.TeamID = v
			}
			if v, ok := meta["mode"].(string); ok {
				facts.Mode = v
			}
			if v, ok := meta["pause_reason"].(string); ok {
				facts.PauseReason = v
			}
			if v, ok := meta["source"].(string); ok {
				facts.Source = v
			}
		}
	}
	view.ProjectID = facts.ProjectKey
	view.Title = facts.Title
	view.ProjectStatus = facts.Status
	view.PlanType = facts.PlanType
	view.TeamID = facts.TeamID
	view.Mode = facts.Mode
	view.PauseReason = facts.PauseReason
	view.Source = facts.Source
	// The legacy model has one loop per project; a loop row without the
	// project is not a loop plan for projection purposes.
	var loopStatus, pauseSources string
	err = s.DB.QueryRowContext(ctx, "SELECT status, COALESCE(pause_sources_json, '') FROM loops WHERE project_uid = ? ORDER BY updated_at DESC LIMIT 1", projectUID).Scan(&loopStatus, &pauseSources)
	if errors.Is(err, sql.ErrNoRows) {
		loopStatus = ""
		pauseSources = ""
	} else if err != nil {
		return nil, fmt.Errorf("task: get workflow loop: %w", err)
	}
	facts.LoopStatus = loopStatus
	facts.LoopPaused = loopHasPauseSource(pauseSources)
	wfNodes, wfEdges, next, interrupts, values := ProjectWorkflowView(facts)
	view.WfNodes = wfNodes
	view.WfEdges = wfEdges
	view.Next = next
	view.Interrupts = interrupts
	view.Values = values
	return view, nil
}

// loopHasPauseSource reports whether the loop pause_sources_json carries a
// non-empty source (controller loopPaused semantics).
func loopHasPauseSource(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	var sources []any
	if err := json.Unmarshal([]byte(raw), &sources); err != nil {
		return false
	}
	for _, v := range sources {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

func metaString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func metaStrings(m map[string]any, key string) []string {
	raw, ok := m[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func legacyTasks(legacy map[string]any) []map[string]any {
	return legacyTaskArray(legacy["tasks"])
}

// legacyGraphTasks selects the executable graph for the import the same way
// the file-mode renderer does: loop plans render loop.tasks, otherwise
// project tasks (C8; 56 L1287-1290).
func legacyGraphTasks(legacy map[string]any) []map[string]any {
	if metaString(legacy, "plan_type") == "loop" {
		if loop, ok := legacy["loop"].(map[string]any); ok {
			if ts := legacyTaskArray(loop["tasks"]); ts != nil {
				return ts
			}
		}
	}
	return legacyTasks(legacy)
}

func legacyTaskArray(v any) []map[string]any {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// syncLegacyProjectFields mirrors the legacy meta's project-level fields
// onto the projects row so the DB five-tuple projection can reproduce the
// file-mode output (F1): status plus the metadata fields the projection
// reads (plan_type/team_id/mode/pause_reason/source). It merges into
// metadata_json in Go (read-modify-write; no JSON_MERGE_PATCH, which keeps
// the seekdb 5.7-compatible DDL constraint) and skips the write when
// nothing changed, so repeated idempotent syncs do not churn the row.
// workflow_instances.status is mirrored too (the lifecycle owns the
// instance status; a paused project pauses its instance).
func (s *Store) syncLegacyProjectFields(ctx context.Context, tx *sql.Tx, projectUID string, legacy map[string]any, now time.Time) error {
	var metadata []byte
	var currentStatus string
	err := tx.QueryRowContext(ctx, "SELECT status, COALESCE(metadata_json, '') FROM projects WHERE project_uid = ?", projectUID).Scan(&currentStatus, &metadata)
	if err != nil {
		return fmt.Errorf("task: sync project fields read: %w", err)
	}
	meta := map[string]any{}
	if len(metadata) > 0 {
		if err := json.Unmarshal(metadata, &meta); err != nil {
			meta = map[string]any{}
		}
	}
	changed := false
	for _, key := range []string{"plan_type", "team_id", "mode", "pause_reason", "source"} {
		if v := metaString(legacy, key); v != "" {
			if fmt.Sprint(meta[key]) != v {
				meta[key] = v
				changed = true
			}
		}
	}
	// 13/28 §4.1/§7.6: keep the raw legacy requester and the legacy project
	// room id in metadata_json. The latter lets project-room-migrate recover
	// a binding from the work row even when Res was unavailable at import
	// time; the binding itself is still projected by importLegacyProjectRooms.
	if v := strings.TrimSpace(metaString(legacy, "requester")); v != "" {
		if fmt.Sprint(meta["legacy_requester"]) != v {
			meta["legacy_requester"] = v
			changed = true
		}
	}
	if raw := strings.TrimSpace(metaString(legacy, "project_room_id")); raw != "" {
		if fmt.Sprint(meta["legacy_project_room_id"]) != raw {
			meta["legacy_project_room_id"] = raw
			changed = true
		}
		if room := normalizeLegacyRoomID(raw); room != "" && fmt.Sprint(meta["project_room_id"]) != room {
			meta["project_room_id"] = room
			changed = true
		}
	}
	newStatus := currentStatus
	if raw := strings.ToLower(strings.TrimSpace(metaString(legacy, "status"))); raw != "" {
		newStatus = raw
	}
	if !changed && newStatus == currentStatus {
		return nil
	}
	merged, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("task: sync project fields marshal: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE projects SET status = ?, metadata_json = ?, updated_at = ? WHERE project_uid = ?", newStatus, string(merged), now, projectUID); err != nil {
		return fmt.Errorf("task: sync project fields update: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE workflow_instances SET status = ? WHERE project_uid = ? AND scope = 'project'", newStatus, projectUID); err != nil {
		return fmt.Errorf("task: sync project fields instances: %w", err)
	}
	return nil
}

func fallback(v, def string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return def
}

var _ = time.Now
