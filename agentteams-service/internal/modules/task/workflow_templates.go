package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// F3: template lifecycle and instance pinning , §10 L581).
//
// A template version is immutable once written: UpsertWorkflowTemplate
// appends a new version for changed definitions and
// PublishWorkflowTemplate only moves the version status (draft ->
// published). Instances pin a (template_id, template_version) pair;
// re-instantiating with the same pin and unchanged definition is a no-op,
// and upgrades are explicit (UpgradeProjectWorkflowTemplate) so an
// in-flight instance is never silently re-templated.

// WorkflowInstantiateReport is the outcome of one instantiate call.
type WorkflowInstantiateReport struct {
	ProjectUID      string
	InstanceID      string
	InstanceVersion int64
	TemplateID      string
	TemplateVersion int
	DefinitionHash  string
	Nodes           int
	Edges           int
	Changed         bool
}

// getWorkflowTemplateTx is GetWorkflowTemplate bound to a transaction
// (version 0 = current).
func (s *Store) getWorkflowTemplateTx(ctx context.Context, tx *sql.Tx, id string, version int) (*WorkflowTemplate, error) {
	var t WorkflowTemplate
	var def []byte
	if err := tx.QueryRowContext(ctx, "SELECT template_id, template_key, name, scope, current_version FROM workflow_templates WHERE template_id = ?", id).
		Scan(&t.ID, &t.Key, &t.Name, &t.Scope, &t.Version); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("task: get workflow template: %w", err)
	}
	if version <= 0 {
		version = t.Version
	}
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(definition_json, '{}') FROM workflow_template_versions WHERE template_id = ? AND version = ?", id, version).Scan(&def); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("task: get template version: %w", err)
	}
	t.Version = version
	t.Definition = def
	return &t, nil
}

// PublishWorkflowTemplate publishes one template version (U3: direct
// publish). It marks the version 'published' and points the template header
// at it. version 0 = the header's current version. Republishing the
// already-published current version is an idempotent no-op; publishing an
// older published version moves the pointer. Definition bytes are never
// touched (version immutability).
func (s *Store) PublishWorkflowTemplate(ctx context.Context, templateID string, version int, a Actor) (*WorkflowTemplate, error) {
	if templateID == "" {
		return nil, invalidRequest("task: publish template: template_id is required")
	}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		var cur int
		if err := tx.QueryRowContext(ctx, "SELECT current_version FROM workflow_templates WHERE template_id = ?", templateID).Scan(&cur); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("task: publish template read: %w", err)
		}
		if version <= 0 {
			version = cur
		}
		var status string
		var publishedAt sql.NullTime
		if err := tx.QueryRowContext(ctx, "SELECT status, published_at FROM workflow_template_versions WHERE template_id = ? AND version = ?", templateID, version).Scan(&status, &publishedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("task: publish template version read: %w", err)
		}
		if status == "published" && version == cur && publishedAt.Valid {
			return nil
		}
		switch status {
		case "draft":
			if _, err := tx.ExecContext(ctx, "UPDATE workflow_template_versions SET status = 'published', published_at = ? WHERE template_id = ? AND version = ?", now, templateID, version); err != nil {
				return fmt.Errorf("task: publish template version: %w", err)
			}
		case "published":
			// Older published version: only the header pointer moves.
		default:
			return fmt.Errorf("task: publish template: version %d has status %s", version, status)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_templates SET status = 'published', current_version = ?, updated_at = ? WHERE template_id = ?", version, now, templateID); err != nil {
			return fmt.Errorf("task: publish template header: %w", err)
		}
		v := int64(version)
		return auditRecordResource(ctx, tx, a, "workflow.template.publish", "", "", &v, now)
	})
	if err != nil {
		return nil, err
	}
	t, err := s.GetWorkflowTemplate(ctx, templateID, version)
	if err != nil {
		return nil, err
	}
	return t, nil
}

// ListWorkflowTemplatesVisible lists templates visible to a caller with the
// given visibility: global templates are readable by all projects;
// team/project scopes resolve against the caller's team/project uids, with
// team references expanded through the resources projection. An empty scope
// returns all visible scopes; a concrete scope is applied as an additional
// filter, never as an extra visibility branch.
func (s *Store) ListWorkflowTemplatesVisible(ctx context.Context, scope, teamUID, projectUID string) ([]WorkflowTemplate, error) {
	// Global templates are always visible; team/project rows only match a
	// concrete, non-empty caller scope (an empty caller uid must not see
	// owner-less team/project templates).
	clauses := []string{"scope = 'global'"}
	args := []any{}
	if teamUID != "" {
		refs := s.expandTeamRefs(ctx, teamUID)
		if len(refs) == 0 {
			refs = []string{teamUID}
		}
		clauses = append(clauses, "(scope = 'team' AND owner_team_uid IN ("+sqlPlaceholders(len(refs))+"))")
		for _, ref := range refs {
			args = append(args, ref)
		}
	}
	if projectUID != "" {
		clauses = append(clauses, "(scope = 'project' AND owner_project_uid = ?)")
		args = append(args, projectUID)
	}
	where := "(" + strings.Join(clauses, " OR ") + ")"
	if scope != "" {
		where += " AND scope = ?"
		args = append(args, scope)
	}
	base := "SELECT template_id, template_key, name, scope, current_version FROM workflow_templates WHERE " +
		where + " ORDER BY updated_at DESC"
	rows, err := s.DB.QueryContext(ctx, base, args...)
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

// templateGraph is the canonical template definition shape.
type templateGraph struct {
	Nodes []templateNode `json:"nodes"`
	Edges []templateEdge `json:"edges"`
}

type templateNode struct {
	NodeKey string `json:"node_key"`
	Title   string `json:"title"`
	Kind    string `json:"kind"`
	// Config is the node gate config (C5, : e.g.
	// {"quorum": 2, "roles": ["owner","admin"]} for approval nodes.
	// Empty/absent means {} at instantiation.
	Config json.RawMessage `json:"config"`
}

type templateEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func parseTemplateDefinition(definition []byte) (*templateGraph, error) {
	var g templateGraph
	if len(definition) == 0 {
		return &g, nil
	}
	if err := json.Unmarshal(definition, &g); err != nil {
		return nil, invalidRequest("task: template definition: " + err.Error())
	}
	return &g, nil
}

type nodeFact struct {
	Key   string `json:"node_key"`
	Type  string `json:"node_type"`
	Title string `json:"title"`
	// Config is the normalized config_json (see normalizeNodeConfig) so
	// config-only template changes are detected by graphDigest (C5).
	Config json.RawMessage `json:"config"`
}

type edgeFact struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// normalizeNodeConfig canonicalizes a node config_json for digest
// comparison: empty / whitespace / JSON null becomes {}, otherwise the
// JSON value is unmarshaled and re-marshaled (object keys sorted,
// whitespace removed) so formatting jitter — including MySQL JSON column
// re-rendering — does not change the graph digest (C5, . Non-JSON
// bytes are compared trimmed-raw as a best effort (the column is
// JSON-typed, so a live schema cannot hold invalid JSON).
func normalizeNodeConfig(b []byte) []byte {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		return []byte("{}")
	}
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return []byte(s)
	}
	out, err := json.Marshal(v)
	if err != nil {
		return []byte(s)
	}
	return out
}

// graphDigest digests the node/edge facts of one graph (sorted), so the
// template definition and the stored instance graph compare byte-stable.
// Node facts carry the normalized config_json (C5): a config-only template
// change changes the digest.
func graphDigest(nodes []nodeFact, edges []edgeFact) string {
	// Normalize nil vs empty slices: json.Marshal renders them as null
	// vs [] and the digests would diverge for an empty graph.
	if nodes == nil {
		nodes = []nodeFact{}
	}
	if edges == nil {
		edges = []edgeFact{}
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Key < nodes[j].Key })
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].From != edges[j].From {
			return edges[i].From < edges[j].From
		}
		return edges[i].To < edges[j].To
	})
	b, _ := json.Marshal(map[string]any{"nodes": nodes, "edges": edges})
	return sha256hex(b)
}

func templateGraphFacts(g *templateGraph) ([]nodeFact, []edgeFact) {
	nodes := make([]nodeFact, 0, len(g.Nodes))
	for _, tn := range g.Nodes {
		kind := tn.Kind
		if kind == "" {
			kind = "task"
		}
		title := tn.Title
		if title == "" {
			title = tn.NodeKey
		}
		nodes = append(nodes, nodeFact{Key: tn.NodeKey, Type: kind, Title: title, Config: normalizeNodeConfig(tn.Config)})
	}
	edges := make([]edgeFact, 0, len(g.Edges))
	for _, te := range g.Edges {
		if te.From == "" || te.To == "" {
			continue
		}
		edges = append(edges, edgeFact{From: te.From, To: te.To})
	}
	return nodes, edges
}

// graphCounts returns the stored node/edge counts of one instance.
func graphCounts(ctx context.Context, tx *sql.Tx, instanceID string) (int, int, error) {
	var nodes, edges int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflow_nodes WHERE instance_id = ?", instanceID).Scan(&nodes); err != nil {
		return 0, 0, fmt.Errorf("task: instance node count: %w", err)
	}
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflow_edges WHERE instance_id = ? AND edge_type = 'depends_on'", instanceID).Scan(&edges); err != nil {
		return 0, 0, fmt.Errorf("task: instance edge count: %w", err)
	}
	return nodes, edges, nil
}

// storedGraphFacts reads the node/edge facts of one instance (same shape
// as templateGraphFacts) for digest comparison.
func storedGraphFacts(ctx context.Context, tx *sql.Tx, instanceID string) ([]nodeFact, []edgeFact, error) {
	rows, err := tx.QueryContext(ctx, "SELECT node_key, node_type, title, config_json FROM workflow_nodes WHERE instance_id = ? ORDER BY node_key", instanceID)
	if err != nil {
		return nil, nil, fmt.Errorf("task: instance graph read: %w", err)
	}
	var nodes []nodeFact
	for rows.Next() {
		var n nodeFact
		var cfg []byte
		if err := rows.Scan(&n.Key, &n.Type, &n.Title, &cfg); err != nil {
			rows.Close()
			return nil, nil, err
		}
		n.Config = normalizeNodeConfig(cfg)
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	rows.Close()
	rows, err = tx.QueryContext(ctx, "SELECT from_node, to_node FROM workflow_edges WHERE instance_id = ? AND edge_type = 'depends_on' ORDER BY from_node, to_node", instanceID)
	if err != nil {
		return nil, nil, fmt.Errorf("task: instance edge read: %w", err)
	}
	var edges []edgeFact
	for rows.Next() {
		var e edgeFact
		if err := rows.Scan(&e.From, &e.To); err != nil {
			rows.Close()
			return nil, nil, err
		}
		edges = append(edges, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	rows.Close()
	return nodes, edges, nil
}

// InstantiateProjectWorkflow creates (or refreshes) the project's workflow
// instance from a pinned template version instantiate). It pins
// (template_id, template_version) on the project instance, (re)writes the
// node/edge graph from the version definition and appends an
// 'instantiated' workflow event. Re-calling with the same pin and an
// unchanged graph is a no-op (no version bump, no event). version 0 pins
// the template's current version.
func (s *Store) InstantiateProjectWorkflow(ctx context.Context, projectUID, templateID string, version int, a Actor) (*WorkflowInstantiateReport, error) {
	if projectUID == "" {
		return nil, invalidRequest("task: instantiate workflow: project_uid is required")
	}
	if templateID == "" {
		return nil, invalidRequest("task: instantiate workflow: template_id is required")
	}
	report := &WorkflowInstantiateReport{ProjectUID: projectUID, TemplateID: templateID}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		if err := tx.QueryRowContext(ctx, "SELECT 1 FROM projects WHERE project_uid = ?", projectUID).Scan(new(int)); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("task: instantiate workflow project: %w", err)
		}
		var current int
		if err := tx.QueryRowContext(ctx, "SELECT current_version FROM workflow_templates WHERE template_id = ?", templateID).Scan(&current); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("task: instantiate template read: %w", err)
		}
		if version <= 0 {
			version = current
		}
		tpl, err := s.getWorkflowTemplateTx(ctx, tx, templateID, version)
		if err != nil {
			return err
		}
		graph, err := parseTemplateDefinition(tpl.Definition)
		if err != nil {
			return err
		}
		wantNodes, wantEdges := templateGraphFacts(graph)
		wantHash := graphDigest(wantNodes, wantEdges)
		report.TemplateVersion = version
		report.DefinitionHash = wantHash

		// Instance upsert mirrors the import path (scope='project',
		// instance_key='default'; C2 keeps the code convention).
		var instanceID string
		var curTemplate sql.NullString
		var curVersion sql.NullInt64
		var instanceVersion int64
		lookupErr := tx.QueryRowContext(ctx, "SELECT instance_id, template_id, template_version, version FROM workflow_instances WHERE project_uid = ? AND scope = 'project' AND instance_key = 'default'", projectUID).
			Scan(&instanceID, &curTemplate, &curVersion, &instanceVersion)
		switch {
		case errors.Is(lookupErr, sql.ErrNoRows):
			instanceID = NewID()
			principal := a.ID
			if principal == "" {
				principal = NewID()
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_instances (instance_id, project_uid, scope, instance_key, template_id, template_version, status, version, created_by_type, created_by_principal_uid, created_at, updated_at) VALUES (?, ?, 'project', 'default', ?, ?, 'active', 1, 'system', ?, ?, ?)",
				instanceID, projectUID, templateID, version, principal, now, now); err != nil {
				return fmt.Errorf("task: instantiate workflow instance: %w", err)
			}
			instanceVersion = 1
		case lookupErr != nil:
			return fmt.Errorf("task: instantiate instance lookup: %w", lookupErr)
		default:
			samePin := curTemplate.Valid && curTemplate.String == templateID && curVersion.Valid && int(curVersion.Int64) == version
			if samePin {
				haveNodes, haveEdges, err := storedGraphFacts(ctx, tx, instanceID)
				if err != nil {
					return err
				}
				if graphDigest(haveNodes, haveEdges) == wantHash {
					report.InstanceID = instanceID
					report.InstanceVersion = instanceVersion
					report.Nodes, report.Edges, err = graphCounts(ctx, tx, instanceID)
					if err != nil {
						return err
					}
					return linkProjectWorkflowInstance(ctx, tx, projectUID, instanceID)
				}
			}
			if _, err := tx.ExecContext(ctx, "UPDATE workflow_instances SET template_id = ?, template_version = ?, version = version + 1, updated_at = ? WHERE instance_id = ?", templateID, version, now, instanceID); err != nil {
				return fmt.Errorf("task: instantiate instance pin: %w", err)
			}
			instanceVersion++
		}

		// Graph replacement (new instance, pin change, or graph drift).
		if _, err := tx.ExecContext(ctx, "DELETE FROM workflow_nodes WHERE instance_id = ?", instanceID); err != nil {
			return fmt.Errorf("task: instantiate nodes clear: %w", err)
		}
		for _, tn := range graph.Nodes {
			kind := tn.Kind
			if kind == "" {
				kind = "task"
			}
			title := tn.Title
			if title == "" {
				title = tn.NodeKey
			}
			// The node config (gate config, C5 §4.7) is written as-is; empty
			// → '{}' so config_json is never NULL on instantiate-created rows.
			cfg := normalizeNodeConfig(tn.Config)
			if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_nodes (instance_id, node_key, node_type, title, status, task_id, config_json, updated_at, version) VALUES (?, ?, ?, ?, 'planned', NULL, ?, ?, 1)",
				instanceID, tn.NodeKey, kind, title, cfg, now); err != nil {
				return fmt.Errorf("task: instantiate node: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM workflow_edges WHERE instance_id = ? AND edge_type = 'depends_on'", instanceID); err != nil {
			return fmt.Errorf("task: instantiate edges clear: %w", err)
		}
		for _, te := range graph.Edges {
			if te.From == "" || te.To == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_edges (instance_id, from_node, to_node, edge_type) VALUES (?, ?, ?, 'depends_on')", instanceID, te.From, te.To); err != nil {
				return fmt.Errorf("task: instantiate edge: %w", err)
			}
		}

		// Append-only event (seq per instance).
		var lastSeq int64
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) FROM workflow_events WHERE instance_id = ?", instanceID).Scan(&lastSeq); err != nil {
			return fmt.Errorf("task: instantiate event seq: %w", err)
		}
		actorType, actorID := "system", "system"
		if a.Type != "" {
			actorType = a.Type
		}
		if a.ID != "" {
			actorID = a.ID
		}
		payload, _ := json.Marshal(map[string]any{
			"template_id":      templateID,
			"template_version": version,
			"definition_hash":  wantHash,
		})
		if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_events (event_id, project_uid, instance_id, seq, event_type, actor_type, actor_id, payload_json, source, created_at) VALUES (?, ?, ?, ?, 'instantiated', ?, ?, ?, 'live', ?)",
			NewID(), projectUID, instanceID, lastSeq+1, actorType, actorID, payload, now); err != nil {
			return fmt.Errorf("task: instantiate event: %w", err)
		}

		report.InstanceID = instanceID
		report.InstanceVersion = instanceVersion
		report.Nodes, report.Edges, err = graphCounts(ctx, tx, instanceID)
		if err != nil {
			return err
		}
		report.Changed = true
		v := instanceVersion
		if err := auditRecordResource(ctx, tx, a, "workflow.instantiate", projectUID, "", &v, now); err != nil {
			return err
		}
		return linkProjectWorkflowInstance(ctx, tx, projectUID, instanceID)
	})
	if err != nil {
		return nil, err
	}
	return report, nil
}

// UpgradeProjectWorkflowTemplate explicitly re-pins a project instance to a
// new published version of its template : 升级显式). It changes only
// the pin and instance version and appends a 'template_upgraded' event; the
// node graph is left untouched until the next replan/re-instantiate.
func (s *Store) UpgradeProjectWorkflowTemplate(ctx context.Context, projectUID, templateID string, version int, a Actor) (*WorkflowInstantiateReport, error) {
	if projectUID == "" {
		return nil, invalidRequest("task: upgrade template: project_uid is required")
	}
	if templateID == "" {
		return nil, invalidRequest("task: upgrade template: template_id is required")
	}
	if version <= 0 {
		return nil, invalidRequest("task: upgrade template: version is required (explicit target)")
	}
	report := &WorkflowInstantiateReport{ProjectUID: projectUID, TemplateID: templateID, TemplateVersion: version}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		var instanceID string
		var pinnedTemplate sql.NullString
		var instanceVersion int64
		if err := tx.QueryRowContext(ctx, "SELECT instance_id, template_id, version FROM workflow_instances WHERE project_uid = ? AND scope = 'project' AND instance_key = 'default'", projectUID).
			Scan(&instanceID, &pinnedTemplate, &instanceVersion); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("task: upgrade instance lookup: %w", err)
		}
		if !pinnedTemplate.Valid || pinnedTemplate.String != templateID {
			return fmt.Errorf("task: upgrade template: instance is not pinned to template %s", templateID)
		}
		var status string
		if err := tx.QueryRowContext(ctx, "SELECT status FROM workflow_template_versions WHERE template_id = ? AND version = ?", templateID, version).Scan(&status); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("task: upgrade version read: %w", err)
		}
		if status != "published" {
			return fmt.Errorf("task: upgrade template: version %d is not published", version)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_instances SET template_version = ?, version = version + 1, updated_at = ? WHERE instance_id = ?", version, now, instanceID); err != nil {
			return fmt.Errorf("task: upgrade instance pin: %w", err)
		}
		var lastSeq int64
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) FROM workflow_events WHERE instance_id = ?", instanceID).Scan(&lastSeq); err != nil {
			return fmt.Errorf("task: upgrade event seq: %w", err)
		}
		actorType, actorID := "system", "system"
		if a.Type != "" {
			actorType = a.Type
		}
		if a.ID != "" {
			actorID = a.ID
		}
		payload, _ := json.Marshal(map[string]any{
			"template_id":      templateID,
			"template_version": version,
		})
		if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_events (event_id, project_uid, instance_id, seq, event_type, actor_type, actor_id, payload_json, source, created_at) VALUES (?, ?, ?, ?, 'template_upgraded', ?, ?, ?, 'live', ?)",
			NewID(), projectUID, instanceID, lastSeq+1, actorType, actorID, payload, now); err != nil {
			return fmt.Errorf("task: upgrade event: %w", err)
		}
		report.InstanceID = instanceID
		report.InstanceVersion = instanceVersion + 1
		report.Changed = true
		v := report.InstanceVersion
		if err := auditRecordResource(ctx, tx, a, "workflow.template.upgrade", projectUID, "", &v, now); err != nil {
			return err
		}
		return linkProjectWorkflowInstance(ctx, tx, projectUID, instanceID)
	})
	if err != nil {
		return nil, err
	}
	return report, nil
}
