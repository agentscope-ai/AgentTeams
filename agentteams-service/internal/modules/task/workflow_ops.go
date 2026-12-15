package task

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// WorkflowTemplate is one template header plus the current version body.
type WorkflowTemplate struct {
	ID              string
	Key             string
	Name            string
	Scope           string
	OwnerTeamUID    string
	OwnerProjectUID string
	Version         int
	Definition      json.RawMessage
}

// UpsertWorkflowTemplate creates a template or appends a new version. The
// definition is immutable per version; re-upserting identical bytes is a
// no-op. This legacy form leaves the owner columns empty; callers that need
// an owner-scoped template use UpsertWorkflowTemplateScoped.
func (s *Store) UpsertWorkflowTemplate(ctx context.Context, id, key, name, scope string, definition []byte, a Actor) (*WorkflowTemplate, error) {
	return s.upsertWorkflowTemplate(ctx, id, key, name, scope, "", "", definition, a, false)
}

// UpsertWorkflowTemplateScoped creates or versions a template owned by a team
// or project. global templates carry no owner; team templates require
// ownerTeamUID and project templates require ownerProjectUID. Existing rows
// keep their original scope and owner (only the definition and name change).
func (s *Store) UpsertWorkflowTemplateScoped(ctx context.Context, id, key, name, scope, ownerTeamUID, ownerProjectUID string, definition []byte, a Actor) (*WorkflowTemplate, error) {
	return s.upsertWorkflowTemplate(ctx, id, key, name, scope, ownerTeamUID, ownerProjectUID, definition, a, true)
}

func (s *Store) upsertWorkflowTemplate(ctx context.Context, id, key, name, scope, ownerTeamUID, ownerProjectUID string, definition []byte, a Actor, validateScope bool) (*WorkflowTemplate, error) {
	if key == "" || name == "" {
		return nil, invalidRequest("task: workflow template key and name are required")
	}
	if scope == "" {
		scope = "global"
	}
	if validateScope {
		switch scope {
		case "global", "team", "project":
		default:
			return nil, invalidRequest("task: workflow template scope must be global, team, or project")
		}
	}
	if len(definition) == 0 {
		// Read path treats a missing definition as '{}' (COALESCE); mirror
		// that on write so a metadata-only upsert does not hit the
		// NOT NULL column.
		definition = []byte("{}")
	}
	if id == "" {
		id = NewID()
	}
	hash := sha256hex(definition)
	var ver int
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		var current int
		var currentHash string
		err := tx.QueryRowContext(ctx, "SELECT current_version FROM workflow_templates WHERE template_id = ?", id).Scan(&current)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if validateScope {
				switch scope {
				case "team":
					if ownerTeamUID == "" {
						return invalidRequest("task: team workflow template requires team_uid")
					}
					ownerProjectUID = ""
				case "project":
					if ownerProjectUID == "" {
						return invalidRequest("task: project workflow template requires project_uid")
					}
					ownerTeamUID = ""
				default:
					ownerTeamUID, ownerProjectUID = "", ""
				}
			}
			principal := a.ID
			if principal == "" {
				principal = NewID()
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_templates (template_id, template_key, name, scope, owner_team_uid, owner_project_uid, status, current_version, created_by_type, created_by_principal_uid, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, 'draft', 1, 'system', ?, ?, ?)",
				id, key, name, scope, nullStr(ownerTeamUID), nullStr(ownerProjectUID), principal, now, now); err != nil {
				return fmt.Errorf("task: insert workflow template: %w", err)
			}
			if err := insertTemplateVersion(ctx, tx, id, 1, definition, hash, a, now); err != nil {
				return err
			}
			ver = 1
			v := int64(1)
			return auditRecordResource(ctx, tx, a, "workflow.template.create", "", "", &v, now)
		case err != nil:
			return fmt.Errorf("task: read workflow template: %w", err)
		}
		if err := tx.QueryRowContext(ctx, "SELECT definition_hash FROM workflow_template_versions WHERE template_id = ? AND version = ?", id, current).Scan(&currentHash); err != nil {
			return fmt.Errorf("task: read template version: %w", err)
		}
		if currentHash == hash {
			ver = current
			return nil
		}
		next := current + 1
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_templates SET name = ?, current_version = ?, updated_at = ? WHERE template_id = ?", name, next, now, id); err != nil {
			return fmt.Errorf("task: update workflow template: %w", err)
		}
		if err := insertTemplateVersion(ctx, tx, id, next, definition, hash, a, now); err != nil {
			return err
		}
		ver = next
		v := int64(next)
		return auditRecordResource(ctx, tx, a, "workflow.template.create", "", "", &v, now)
	})
	if err != nil {
		return nil, err
	}
	return s.GetWorkflowTemplate(ctx, id, ver)
}

// GetWorkflowTemplateHeader reads one template header including its scope
// owner, without loading a version definition.
func (s *Store) GetWorkflowTemplateHeader(ctx context.Context, id string) (*WorkflowTemplate, error) {
	var t WorkflowTemplate
	if err := s.DB.QueryRowContext(ctx, "SELECT template_id, template_key, name, scope, current_version, COALESCE(owner_team_uid, ''), COALESCE(owner_project_uid, '') FROM workflow_templates WHERE template_id = ?", id).
		Scan(&t.ID, &t.Key, &t.Name, &t.Scope, &t.Version, &t.OwnerTeamUID, &t.OwnerProjectUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("task: get workflow template header: %w", err)
	}
	return &t, nil
}

func insertTemplateVersion(ctx context.Context, tx *sql.Tx, id string, version int, definition []byte, hash string, a Actor, now time.Time) error {
	principal := a.ID
	if principal == "" {
		principal = NewID()
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_template_versions (template_id, version, schema_version, definition_json, definition_hash, status, created_by_type, created_by_principal_uid, created_at) VALUES (?, ?, 1, ?, ?, 'draft', 'system', ?, ?)",
		id, version, definition, hash, principal, now); err != nil {
		return fmt.Errorf("task: insert template version: %w", err)
	}
	return nil
}

// GetWorkflowTemplate reads one version (0 = current).
func (s *Store) GetWorkflowTemplate(ctx context.Context, id string, version int) (*WorkflowTemplate, error) {
	var t WorkflowTemplate
	var def []byte
	// Always load the identity row: version-pinned reads (version > 0) must
	// return the template fields, not just the version payload.
	if err := s.DB.QueryRowContext(ctx, "SELECT template_id, template_key, name, scope, current_version FROM workflow_templates WHERE template_id = ?", id).
		Scan(&t.ID, &t.Key, &t.Name, &t.Scope, &t.Version); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("task: get workflow template: %w", err)
	}
	if version <= 0 {
		version = t.Version
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT COALESCE(definition_json, '{}') FROM workflow_template_versions WHERE template_id = ? AND version = ?", id, version).Scan(&def); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("task: get template version: %w", err)
	}
	t.Version = version
	t.Definition = def
	return &t, nil
}

// ListWorkflowTemplates lists templates (newest first).
func (s *Store) ListWorkflowTemplates(ctx context.Context) ([]WorkflowTemplate, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT template_id, template_key, name, scope, current_version FROM workflow_templates ORDER BY updated_at DESC")
	if err != nil {
		return nil, fmt.Errorf("task: list workflow templates: %w", err)
	}
	defer rows.Close()
	var out []WorkflowTemplate
	for rows.Next() {
		var t WorkflowTemplate
		if err := rows.Scan(&t.ID, &t.Key, &t.Name, &t.Scope, &t.Version); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// WorkflowApproval is one reviewer decision on an approval node.
type WorkflowApproval struct {
	ApprovalID string
	InstanceID string
	NodeKey    string
	ReviewerID string
	Decision   string
	Comment    string
	DecidedAt  time.Time
	// NodeStatus is the approval node status after the decision's gate ran
	// (DecideWorkflowApproval fills it; ListWorkflowApprovals leaves it
	// empty — the list is a decision log, not a node state).
	NodeStatus string
}

// approvalNodeGate is the approval-node gate parsed from
// workflow_nodes.config_json: {"quorum": 2, "roles": ["owner", "admin"]}.
// Missing/malformed fields fall back to the defaults (quorum 1, no role
// gate) in normalize.
type approvalNodeGate struct {
	Quorum int      `json:"quorum"`
	Roles  []string `json:"roles"`
}

// normalize applies the gate defaults (C5, : quorum=1, roles=[]).
func (g *approvalNodeGate) normalize() {
	if g.Quorum < 1 {
		g.Quorum = 1
	}
}

// callerRoleQualifies reports whether one of the caller's member roles
// (ActorID / OnBehalfOfID in project_members) is in roles. Team access and
// the owner-team shortcut never satisfy the role gate (C5, :
// 「团队访问不计入角色门」).
func callerRoleQualifies(members map[string]string, c Caller, roles []string) bool {
	if c.ActorID == "" {
		return false
	}
	role, ok := members[c.ActorID]
	if !ok {
		return false
	}
	got := canonicalRole(role)
	for _, want := range roles {
		if got == canonicalRole(want) {
			return true
		}
	}
	return false
}

// DecideWorkflowApproval records one reviewer decision on an approval node
// and advances the node through its gate (C5, L582: 「审批节点按
// 角色/人数推进；可审自己的合并」). One fail-closed transaction; any error
// rolls back:
//
//  1. SELECT ... FOR UPDATE the node row: it must exist, be an approval
//     node, and be planned/pending/in_progress (Instantiate seeds every
//     node 'planned', C5 进入态放宽), else ErrApprovalSettled (409).
//  2. Load the project ACL: the caller needs >= AccessWrite (reviewing is a
//     write act; viewers 403). A non-empty config roles list additionally
//     requires the caller's member role to be one of them — team access
//     never satisfies the role gate. Self-review is explicitly allowed
//     (L582 可审自己的合并), so there is no reviewer != assignee check.
//  3. A planned or pending node enters in_progress (entered_at,
//     version+1, workflow_events 'approval_started' with from_status =
//     the prior status).
//  4. INSERT the decision row (request_id from the X-Request-Id header,
//     for 0054 idempotency); a duplicate (1062 on uk_workflow_approval)
//     surfaces as
//     ErrApprovalDuplicate (409).
//  5. Gate evaluation over the node's decisions (this tx, after the
//     insert): a rejected decision blocks the node (blocked, version+1,
//     'approval_rejected'); otherwise approved >= quorum completes it
//     (completed, completed_at, version+1, 'approval_passed'), counting
//     only approvals whose reviewer held a configured role when roles are
//     set — workflow_approvals stores no role, so the rows are re-read and
//     filtered in Go against the ACL. changes_requested records the
//     decision only; the node stays in_progress.
//
// The returned decision carries NodeStatus, the node status after the gate.
func (s *Store) DecideWorkflowApproval(ctx context.Context, projectUID, instanceID, nodeKey string, c Caller, decision, comment, requestID string) (*WorkflowApproval, error) {
	switch decision {
	case "approved", "rejected", "changes_requested":
	default:
		return nil, invalidRequest("task: decision must be approved|rejected|changes_requested")
	}
	if nodeKey == "" {
		return nil, invalidRequest("task: node_key is required")
	}
	if instanceID == "" {
		id, err := s.instanceForProject(ctx, projectUID)
		if err != nil {
			return nil, err
		}
		instanceID = id
	}
	reviewerID := c.ActorID
	if reviewerID == "" {
		reviewerID = NewID()
	}
	now := s.now()
	a := &WorkflowApproval{
		ApprovalID: NewID(), InstanceID: instanceID, NodeKey: nodeKey,
		ReviewerID: reviewerID, Decision: decision, Comment: comment, DecidedAt: now,
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		auditActor := Actor{Type: c.ActorType, ID: c.ActorID, OnBehalfOfID: c.OnBehalfOfID, RequestID: requestID}
		recordDecision := func() error {
			return auditRecordResource(ctx, tx, auditActor, "workflow.approval.decide", projectUID, c.TeamUID, nil, now)
		}
		var (
			nodeType, nodeStatus   string
			assigneeType           string
			assigneeID             string
			cfg                    []byte
			enteredAt, completedAt sql.NullTime
			version                int64
		)
		err := tx.QueryRowContext(ctx,
			"SELECT node_type, status, COALESCE(assignee_type,''), COALESCE(assignee_id,''), config_json, entered_at, completed_at, version FROM workflow_nodes WHERE instance_id = ? AND node_key = ? FOR UPDATE",
			instanceID, nodeKey).
			Scan(&nodeType, &nodeStatus, &assigneeType, &assigneeID, &cfg, &enteredAt, &completedAt, &version)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrApprovalSettled
		}
		if err != nil {
			return fmt.Errorf("task: lock approval node: %w", err)
		}
		switch {
		case nodeType != "approval":
			return ErrApprovalSettled
		case nodeStatus != "planned" && nodeStatus != "pending" && nodeStatus != "in_progress":
			return ErrApprovalSettled
		}

		acl, err := s.LoadProjectACL(ctx, projectUID)
		if errors.Is(err, ErrProjectNotFound) {
			return ErrProjectNotFound
		}
		if err != nil {
			return fmt.Errorf("task: approval acl load: %w", err)
		}
		if Evaluate(acl, c) < AccessWrite {
			return ErrForbidden
		}
		var gate approvalNodeGate
		if len(cfg) > 0 {
			_ = json.Unmarshal(cfg, &gate) // malformed/absent fields -> defaults
		}
		gate.normalize()
		if len(gate.Roles) > 0 && !callerRoleQualifies(acl.Members, c, gate.Roles) {
			return fmt.Errorf("%w: approval node requires one of roles %v", ErrForbidden, gate.Roles)
		}

		curStatus := nodeStatus
		curVersion := version
		// Instantiate seeds every node 'planned', so planned and pending
		// both enter in_progress on the first decision (C5 进入态放宽);
		// task nodes are unaffected (they never reach this gate).
		if curStatus == "planned" || curStatus == "pending" {
			if _, err := tx.ExecContext(ctx,
				"UPDATE workflow_nodes SET status = 'in_progress', entered_at = ?, version = version + 1, updated_at = ? WHERE instance_id = ? AND node_key = ?",
				now, now, instanceID, nodeKey); err != nil {
				return fmt.Errorf("task: approval node enter: %w", err)
			}
			fromStatus := curStatus
			curStatus = "in_progress"
			curVersion++
			if err := insertApprovalNodeEvent(ctx, tx, projectUID, instanceID, nodeKey,
				"approval_started", fromStatus, curStatus, assigneeType, assigneeID, curVersion, c, a, now); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(ctx,
			"INSERT INTO workflow_approvals (approval_id, project_uid, instance_id, node_key, reviewer_uid, decision, comment, request_id, decided_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
			a.ApprovalID, projectUID, instanceID, nodeKey, a.ReviewerID, a.Decision, nullStr(comment), nullStr(requestID), now); err != nil {
			if isDuplicateKey(err) {
				return ErrApprovalDuplicate
			}
			return fmt.Errorf("task: insert workflow approval: %w", err)
		}

		// Gate evaluation. A rejection settles the node first: a blocked
		// node is reopened via unblock / re-decision; the quorum never
		// reopens it.
		if a.Decision == "rejected" {
			if _, err := tx.ExecContext(ctx,
				"UPDATE workflow_nodes SET status = 'blocked', version = version + 1, updated_at = ? WHERE instance_id = ? AND node_key = ?",
				now, instanceID, nodeKey); err != nil {
				return fmt.Errorf("task: approval node block: %w", err)
			}
			curVersion++
			if err := insertApprovalNodeEvent(ctx, tx, projectUID, instanceID, nodeKey,
				"approval_rejected", curStatus, "blocked", assigneeType, assigneeID, curVersion, c, a, now); err != nil {
				return err
			}
			a.NodeStatus = "blocked"
			return recordDecision()
		}
		if a.Decision == "approved" {
			approved, err := countQualifyingApprovals(ctx, tx, instanceID, nodeKey, acl.Members, gate.Roles)
			if err != nil {
				return err
			}
			if approved >= gate.Quorum {
				if _, err := tx.ExecContext(ctx,
					"UPDATE workflow_nodes SET status = 'completed', completed_at = ?, version = version + 1, updated_at = ? WHERE instance_id = ? AND node_key = ?",
					now, now, instanceID, nodeKey); err != nil {
					return fmt.Errorf("task: approval node complete: %w", err)
				}
				curVersion++
				if err := insertApprovalNodeEvent(ctx, tx, projectUID, instanceID, nodeKey,
					"approval_passed", curStatus, "completed", assigneeType, assigneeID, curVersion, c, a, now); err != nil {
					return err
				}
				curStatus = "completed"
			}
		}
		a.NodeStatus = curStatus
		return recordDecision()
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

// countQualifyingApprovals counts decision='approved' rows of one node in
// the current tx (after the new decision was inserted). When a role gate is
// configured (roles non-empty) only approvals whose reviewer's member role
// qualifies count — workflow_approvals stores no role, so the rows are
// re-read and filtered in Go against the ACL (C5, .
func countQualifyingApprovals(ctx context.Context, tx *sql.Tx, instanceID, nodeKey string, members map[string]string, roles []string) (int, error) {
	rows, err := tx.QueryContext(ctx, "SELECT reviewer_uid, decision FROM workflow_approvals WHERE instance_id = ? AND node_key = ?", instanceID, nodeKey)
	if err != nil {
		return 0, fmt.Errorf("task: approval quorum read: %w", err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var reviewer, dec string
		if err := rows.Scan(&reviewer, &dec); err != nil {
			return 0, err
		}
		if dec != "approved" {
			continue
		}
		if len(roles) > 0 && !roleInList(members[reviewer], roles) {
			continue
		}
		n++
	}
	return n, rows.Err()
}

func roleInList(role string, roles []string) bool {
	for _, want := range roles {
		if role == want {
			return true
		}
	}
	return false
}

// insertApprovalNodeEvent appends one approval-gate workflow event (the
// timeline / lifecycle mechanism: seq = COALESCE(MAX(seq),0)+1 per
// instance, source 'live').
func insertApprovalNodeEvent(ctx context.Context, tx *sql.Tx, projectUID, instanceID, nodeKey, eventType, fromStatus, toStatus, assigneeType, assigneeID string, nodeVersion int64, c Caller, a *WorkflowApproval, now time.Time) error {
	var seq int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) + 1 FROM workflow_events WHERE instance_id = ?", instanceID).Scan(&seq); err != nil {
		return fmt.Errorf("task: approval event seq: %w", err)
	}
	payload, _ := json.Marshal(map[string]any{
		"node_key": nodeKey, "reviewer": a.ReviewerID, "decision": a.Decision,
		"comment": a.Comment, "assignee_type": assigneeType, "assignee_id": assigneeID,
		"version": nodeVersion,
	})
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO workflow_events (event_id, project_uid, instance_id, seq, event_type, node_key, from_status, to_status, actor_type, actor_id, on_behalf_of_id, payload_json, source, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'live', ?)",
		NewID(), projectUID, instanceID, seq, eventType, nodeKey, fromStatus, toStatus,
		nullStr(c.ActorType), nullStr(c.ActorID), nullStr(c.OnBehalfOfID), string(payload), now); err != nil {
		return fmt.Errorf("task: approval node event: %w", err)
	}
	return nil
}

// ListWorkflowApprovals lists decisions for an instance (newest first).
func (s *Store) ListWorkflowApprovals(ctx context.Context, instanceID string) ([]WorkflowApproval, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT approval_id, instance_id, node_key, reviewer_uid, decision, COALESCE(comment, ''), decided_at FROM workflow_approvals WHERE instance_id = ? ORDER BY decided_at DESC", instanceID)
	if err != nil {
		return nil, fmt.Errorf("task: list workflow approvals: %w", err)
	}
	defer rows.Close()
	var out []WorkflowApproval
	for rows.Next() {
		var a WorkflowApproval
		if err := rows.Scan(&a.ApprovalID, &a.InstanceID, &a.NodeKey, &a.ReviewerID, &a.Decision, &a.Comment, &a.DecidedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// WorkflowCheckpoint is one instance state snapshot.
type WorkflowCheckpoint struct {
	CheckpointID string
	InstanceID   string
	Seq          int64
	Kind         string
	Name         string
	StateHash    string
	CreatedAt    time.Time
}

// CreateWorkflowCheckpoint stores a state snapshot; seq is per instance.
func (s *Store) CreateWorkflowCheckpoint(ctx context.Context, projectUID, instanceID, kind, name string, state []byte, a Actor) (*WorkflowCheckpoint, error) {
	if instanceID == "" {
		id, err := s.instanceForProject(ctx, projectUID)
		if err != nil {
			return nil, err
		}
		instanceID = id
	}
	if kind == "" {
		kind = "auto"
	}
	switch kind {
	case "auto", "manual", "pre_restore", "imported":
	default:
		return nil, errors.New("task: checkpoint kind must be auto|manual|pre_restore|imported")
	}
	now := s.now()
	var seq int64
	var cp WorkflowCheckpoint
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) + 1 FROM workflow_checkpoints WHERE instance_id = ?", instanceID).Scan(&seq); err != nil {
			return fmt.Errorf("task: next checkpoint seq: %w", err)
		}
		cp = WorkflowCheckpoint{
			CheckpointID: NewID(), InstanceID: instanceID, Seq: seq, Kind: kind,
			Name: name, StateHash: sha256hex(state), CreatedAt: now,
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO workflow_checkpoints (checkpoint_id, project_uid, instance_id, seq, kind, name, state_json, state_hash, created_by_type, created_by_principal_uid, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'system', ?, ?)",
			cp.CheckpointID, projectUID, instanceID, seq, kind, nullStr(name), state, cp.StateHash, NewID(), now)
		if err != nil {
			return fmt.Errorf("task: insert workflow checkpoint: %w", err)
		}
		return auditRecordResource(ctx, tx, a, "workflow.checkpoint.create", projectUID, "", nil, now)
	})
	if err != nil {
		return nil, err
	}
	return &cp, nil
}

// ListWorkflowCheckpoints lists snapshots (newest first).
func (s *Store) ListWorkflowCheckpoints(ctx context.Context, instanceID string) ([]WorkflowCheckpoint, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT checkpoint_id, instance_id, seq, kind, COALESCE(name, ''), state_hash, created_at FROM workflow_checkpoints WHERE instance_id = ? ORDER BY seq DESC", instanceID)
	if err != nil {
		return nil, fmt.Errorf("task: list workflow checkpoints: %w", err)
	}
	defer rows.Close()
	var out []WorkflowCheckpoint
	for rows.Next() {
		var cp WorkflowCheckpoint
		if err := rows.Scan(&cp.CheckpointID, &cp.InstanceID, &cp.Seq, &cp.Kind, &cp.Name, &cp.StateHash, &cp.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, cp)
	}
	return out, rows.Err()
}

func (s *Store) instanceForProject(ctx context.Context, projectUID string) (string, error) {
	var id string
	if err := s.DB.QueryRowContext(ctx, "SELECT instance_id FROM workflow_instances WHERE project_uid = ? AND scope = 'project' AND instance_key = 'default'", projectUID).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("%w: workflow instance for %s", ErrNotFound, projectUID)
		}
		return "", fmt.Errorf("task: resolve workflow instance: %w", err)
	}
	return id, nil
}

func sha256hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
