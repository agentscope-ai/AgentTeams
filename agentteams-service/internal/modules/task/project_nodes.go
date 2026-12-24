package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// projectNodeMaxDepth bounds the multi-level project tree (/). The root
// scope is the project uid; nodes may nest as subproject/phase/module packages.
const projectNodeMaxDepth = 16

// ProjectNode is one row of work.project_nodes (work authority per).
type ProjectNode struct {
	NodeID       string          `json:"node_id"`
	ProjectUID   string          `json:"project_uid"`
	ParentNodeID string          `json:"parent_node_id,omitempty"`
	NodeKind     string          `json:"node_kind"`
	Name         string          `json:"name"`
	Path         string          `json:"path"`
	MetadataJSON json.RawMessage `json:"metadata_json,omitempty"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

// CreateProjectNode adds one child node under a project (or under another node).
// The parent must belong to the same project and the tree is depth-bounded.
func (s *Store) CreateProjectNode(ctx context.Context, projectUID, parentNodeID, kind, name string, metadata json.RawMessage, a Actor) (*ProjectNode, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, invalidRequest("task: project node name is required")
	}
	if len([]rune(name)) > 255 {
		return nil, invalidRequest("task: project node name too long")
	}
	kind = strings.TrimSpace(kind)
	if kind == "" {
		kind = "subproject"
	}
	if len(kind) > 32 {
		return nil, invalidRequest("task: project node kind too long")
	}
	parentNodeID = strings.TrimSpace(parentNodeID)
	var metaArg any
	if len(metadata) > 0 && string(metadata) != "null" {
		metaArg = string(metadata)
	}
	now := s.now()
	var node *ProjectNode
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		parentPath := ""
		if parentNodeID != "" {
			var parentProject, parentPathDB string
			err := tx.QueryRowContext(ctx, "SELECT project_uid, path FROM project_nodes WHERE node_id = ?", parentNodeID).Scan(&parentProject, &parentPathDB)
			if errors.Is(err, sql.ErrNoRows) {
				return invalidRequest("task: parent project node not found")
			}
			if err != nil {
				return fmt.Errorf("task: project node parent: %w", err)
			}
			if parentProject != projectUID {
				return invalidRequest("task: parent project node belongs to another project")
			}
			if strings.Count(parentPathDB, "/") >= projectNodeMaxDepth {
				return invalidRequest("task: project node depth exceeds limit")
			}
			parentPath = parentPathDB
		}
		id := NewID()
		path := id
		if parentPath != "" {
			path = parentPath + "/" + id
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO project_nodes (node_id, project_uid, parent_node_id, node_kind, name, path, metadata_json, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
			id, projectUID, nullStr(parentNodeID), kind, name, path, metaArg, now, now); err != nil {
			return fmt.Errorf("task: create project node: %w", err)
		}
		if err := auditRecordResource(ctx, tx, a, "project.createNode", projectUID, "", nil, now); err != nil {
			return err
		}
		node = &ProjectNode{NodeID: id, ProjectUID: projectUID, ParentNodeID: parentNodeID, NodeKind: kind, Name: name, Path: path, MetadataJSON: metadata, CreatedAt: now, UpdatedAt: now}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return node, nil
}

// ListProjectNodes returns the project tree in path order (stable for UI trees).
func (s *Store) ListProjectNodes(ctx context.Context, projectUID string) ([]ProjectNode, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT node_id, project_uid, COALESCE(parent_node_id, ''), node_kind, name, path, metadata_json, created_at, updated_at FROM project_nodes WHERE project_uid = ? ORDER BY path", projectUID)
	if err != nil {
		return nil, fmt.Errorf("task: list project nodes: %w", err)
	}
	defer rows.Close()
	out := []ProjectNode{}
	for rows.Next() {
		var n ProjectNode
		var meta []byte
		if err := rows.Scan(&n.NodeID, &n.ProjectUID, &n.ParentNodeID, &n.NodeKind, &n.Name, &n.Path, &meta, &n.CreatedAt, &n.UpdatedAt); err != nil {
			return nil, err
		}
		if len(meta) > 0 {
			n.MetadataJSON = json.RawMessage(meta)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// GetProjectNode reads one node by id.
func (s *Store) GetProjectNode(ctx context.Context, nodeID string) (*ProjectNode, error) {
	var n ProjectNode
	var meta []byte
	err := s.DB.QueryRowContext(ctx, "SELECT node_id, project_uid, COALESCE(parent_node_id, ''), node_kind, name, path, metadata_json, created_at, updated_at FROM project_nodes WHERE node_id = ?", nodeID).
		Scan(&n.NodeID, &n.ProjectUID, &n.ParentNodeID, &n.NodeKind, &n.Name, &n.Path, &meta, &n.CreatedAt, &n.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("task: get project node: %w", err)
	}
	if len(meta) > 0 {
		n.MetadataJSON = json.RawMessage(meta)
	}
	return &n, nil
}

func (h *Handler) listProjectNodes(w http.ResponseWriter, r *http.Request) {
	p, err := h.Store.GetProjectByRef(r.Context(), strings.TrimSpace(r.PathValue("uid")), CallerProjectRefScope(CallerFromRequest(r)))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if h.ACL != nil {
		if err := h.ACL.Authorize(r.Context(), p.UID, CallerFromRequest(r), false); err != nil {
			if errors.Is(err, ErrForbidden) {
				// hiding contract: denied read == missing project.
				writeTaskError(w, ErrProjectNotFound)
				return
			}
			writeTaskError(w, err)
			return
		}
	}
	nodes, err := h.Store.ListProjectNodes(r.Context(), p.UID)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project_id": p.UID, "nodes": nodes})
}

func (h *Handler) createProjectNode(w http.ResponseWriter, r *http.Request) {
	p, err := h.Store.GetProjectByRef(r.Context(), strings.TrimSpace(r.PathValue("uid")), CallerProjectRefScope(CallerFromRequest(r)))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if err := h.authorizeProject(r.Context(), r, p.UID, true); err != nil {
		writeTaskError(w, err)
		return
	}
	var body struct {
		Name         string          `json:"name"`
		NodeKind     string          `json:"node_kind"`
		ParentNodeID string          `json:"parent_node_id"`
		Metadata     json.RawMessage `json:"metadata_json"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	node, err := h.Store.CreateProjectNode(r.Context(), p.UID, body.ParentNodeID, body.NodeKind, body.Name, body.Metadata, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"node": node})
}

// DeleteProjectNode removes one node or, with recursive, its whole subtree.
// A leaf-only delete is rejected when children exist: callers must opt into
// the cascade explicitly. Both paths are one conditional DELETE statement so
// a concurrent child insert cannot slip between a check and the write.
func (s *Store) DeleteProjectNode(ctx context.Context, projectUID, nodeID string, recursive bool, a Actor) (int64, error) {
	now := s.now()
	var n int64
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var path string
		if err := tx.QueryRowContext(ctx, "SELECT path FROM project_nodes WHERE node_id = ? AND project_uid = ?", nodeID, projectUID).Scan(&path); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("task: project node lookup: %w", err)
		}
		var res sql.Result
		var err error
		if recursive {
			res, err = tx.ExecContext(ctx, "DELETE FROM project_nodes WHERE project_uid = ? AND (node_id = ? OR path LIKE CONCAT(?, '/%'))", projectUID, nodeID, path)
		} else {
			res, err = tx.ExecContext(ctx, "DELETE p FROM project_nodes p LEFT JOIN project_nodes c ON c.project_uid = p.project_uid AND c.parent_node_id = p.node_id WHERE p.project_uid = ? AND p.node_id = ? AND c.node_id IS NULL", projectUID, nodeID)
		}
		if err != nil {
			return fmt.Errorf("task: delete project node: %w", err)
		}
		n, _ = res.RowsAffected()
		if n == 0 {
			return invalidRequest("task: project node has children; delete children first or use recursive")
		}
		return auditRecordResource(ctx, tx, a, "project.deleteNode", projectUID, "", nil, now)
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

func (h *Handler) deleteProjectNode(w http.ResponseWriter, r *http.Request) {
	p, err := h.Store.GetProjectByRef(r.Context(), strings.TrimSpace(r.PathValue("uid")), CallerProjectRefScope(CallerFromRequest(r)))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if err := h.authorizeProject(r.Context(), r, p.UID, true); err != nil {
		writeTaskError(w, err)
		return
	}
	nodeID := strings.TrimSpace(r.PathValue("nodeId"))
	if nodeID == "" {
		writeTaskError(w, invalidRequest("task: project node id is required"))
		return
	}
	recursive := r.URL.Query().Get("recursive") == "1" || r.URL.Query().Get("recursive") == "true"
	count, err := h.Store.DeleteProjectNode(r.Context(), p.UID, nodeID, recursive, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "node_id": nodeID, "count": count})
}
