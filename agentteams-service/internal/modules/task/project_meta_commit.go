package task

// (, DECISION-BATCH-20261121-NIGHT + carrier-trace section 4): the
// service-side generic CAS commit of the project meta document — the
// service-side twin of the controller PutProjectMeta. The body is the FULL
// project document (the GET /projects/{uid} round-trip shape: typed fields
// + residual metadata fields at top level); If-Match carries the document
// ETag (contentETag, MD5 hex of the canonical document bytes) and a
// mismatch is a 409 conflict. The controller gateway (-controller)
// forwards If-Match + body verbatim and echoes the response ETag back to
// the workbench (lead coordination 2026-11-21).
//
// Semantics (documented in the -service report):
//   - typed validation: name non-empty and at most 512 chars (DDL
//     VARCHAR(512)); status within the store domain
//     (active|paused|completed|cancelled, the ProjectAction lifecycle
//     values); owner_scope within the store domain (team|global);
//     anything else is a 400 invalid_request;
//   - typed fields absent from the body leave the current value
//     unchanged; the writable typed set is name / status / owner_scope —
//     the remaining typed keys (project_uid, project_key, owner_team_id,
//     pause_sources, version, created_at, updated_at) are server-owned;
//   - residual fields MERGE into projects.metadata_json (Go
//     read-modify-write, the workflow.go syncLegacyProjectFields
//     precedent); residual keys shadowing a typed key are dropped;
//   - a commit that changes nothing is a no-op returning the current
//     document and ETag without bumping the version;
//   - success = UPDATE projects row + version + 1 + updated_at + audit
//     row (project.meta_commit) + outbox row (kind
//     project_meta_committed; the publisher drops the uncatalogued kind
//     gracefully), returning the updated document and the new ETag.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// ErrProjectMetaCommitConflict marks a project meta commit whose ETag no
// longer matches the current document. The handler answers 409 with the
// conflict envelope.
var ErrProjectMetaCommitConflict = errors.New("task: project meta commit conflict")

// projectMetaTypedKeys are the document keys backed by projects columns
// (server-owned through the meta commit; see the file comment).
var projectMetaTypedKeys = map[string]bool{
	"project_uid": true, "project_key": true, "owner_scope": true, "owner_team_id": true,
	"name": true, "status": true, "pause_sources": true, "version": true,
	"created_at": true, "updated_at": true,
}

// projectStatusDomain is the store's actual project status domain — the
// lifecycle values ProjectAction can produce.
var projectStatusDomain = map[string]bool{
	"active": true, "paused": true, "completed": true, "cancelled": true,
}

// ownerScopeDomain is the store's owner_scope domain (projects.go default
// "team" + the legacy "global" scope).
var ownerScopeDomain = map[string]bool{"team": true, "global": true}

// projectNameMaxLen mirrors the DDL: name VARCHAR(512) NOT NULL.
const projectNameMaxLen = 512

// MetaDocument builds the canonical project meta document from the row:
// the typed fields plus the residual metadata fields at top level. A Go
// map marshals with sorted keys, which is what makes the document — and
// its ETag — deterministic.
func (p *Project) MetaDocument() map[string]any {
	doc := map[string]any{
		"project_uid": p.UID, "project_key": p.Key, "owner_scope": p.OwnerScope,
		"owner_team_id": p.OwnerTeamID, "name": p.Name, "status": p.Status,
		"version":    p.Version,
		"created_at": p.CreatedAt.Format(timeFormat), "updated_at": p.UpdatedAt.Format(timeFormat),
	}
	if len(p.PauseSources) > 0 {
		doc["pause_sources"] = p.PauseSources
	}
	for k, v := range p.Metadata {
		if projectMetaTypedKeys[k] {
			continue
		}
		doc[k] = v
	}
	return doc
}

// CommitProjectMeta applies one CAS meta commit under a row lock. body is
// the full project document, ifMatch the ETag the client read. Returns the
// updated project and its new ETag.
func (s *Store) CommitProjectMeta(ctx context.Context, uid string, body map[string]any, ifMatch string, a Actor) (*Project, string, error) {
	if uidBody, ok := body["project_uid"].(string); ok && strings.TrimSpace(uidBody) != "" && uidBody != uid {
		return nil, "", invalidRequest("task: project meta commit: document project_uid does not match the path")
	}
	name := ""
	if v, ok := body["name"].(string); ok {
		name = strings.TrimSpace(v)
		if name == "" || len(name) > projectNameMaxLen {
			return nil, "", invalidRequest("task: project meta commit: name must be non-empty and at most 512 characters")
		}
	}
	status := ""
	if v, ok := body["status"].(string); ok {
		status = strings.TrimSpace(v)
		if !projectStatusDomain[status] {
			return nil, "", invalidRequest("task: project meta commit: status must be one of active|paused|completed|cancelled")
		}
	}
	ownerScope := ""
	if v, ok := body["owner_scope"].(string); ok {
		ownerScope = strings.TrimSpace(v)
		if !ownerScopeDomain[ownerScope] {
			return nil, "", invalidRequest("task: project meta commit: owner_scope must be team|global")
		}
	}
	now := s.now()
	var out *Project
	var newETag string
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var p Project
		var raw, metaRaw []byte
		var cbType, cbID sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT "+projectColumns+" FROM projects WHERE project_uid = ? FOR UPDATE", uid).
			Scan(&p.UID, &p.Key, &p.OwnerScope, &p.OwnerTeamID, &p.Name, &p.Status, &cbType, &cbID, &raw, &p.Version, &p.CreatedAt, &p.UpdatedAt, &metaRaw)
		p.CreatedByType, p.CreatedByID = cbType.String, cbID.String
		if errors.Is(err, sql.ErrNoRows) {
			return ErrProjectNotFound
		}
		if err != nil {
			return fmt.Errorf("task: project meta commit read: %w", err)
		}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &p.PauseSources)
		}
		unmarshalMetadata(metaRaw, &p.Metadata)
		currentDoc := p.MetaDocument()
		if strings.Trim(ifMatch, string(rune(34))) != contentETag(currentDoc) {
			return fmt.Errorf("task: project meta commit %q: %w", uid, ErrProjectMetaCommitConflict)
		}
		// Residual fields MERGE into the current metadata (Go
		// read-modify-write, the workflow.go precedent).
		merged := map[string]any{}
		for k, v := range p.Metadata {
			merged[k] = v
		}
		for k, v := range body {
			if projectMetaTypedKeys[k] {
				continue
			}
			merged[k] = v
		}
		newMeta := []byte("{}")
		if len(merged) > 0 {
			rawOut, err := json.Marshal(merged)
			if err != nil {
				return fmt.Errorf("task: project meta commit %q merge: %w", uid, err)
			}
			newMeta = rawOut
		}
		currentResidual := map[string]any{}
		for k, v := range currentDoc {
			if !projectMetaTypedKeys[k] {
				currentResidual[k] = v
			}
		}
		curRaw, _ := json.Marshal(currentResidual)
		metaChanged := !bytes.Equal(curRaw, newMeta)
		nextStatus := p.Status
		if status != "" {
			nextStatus = status
		}
		nextName := p.Name
		if name != "" {
			nextName = name
		}
		nextScope := p.OwnerScope
		if ownerScope != "" {
			nextScope = ownerScope
		}
		typedChanged := nextStatus != p.Status || nextName != p.Name || nextScope != p.OwnerScope
		if !typedChanged && !metaChanged {
			// Nothing to write: return the current document untouched.
			out = &p
			newETag = contentETag(currentDoc)
			return nil
		}
		var metaArg any
		if len(merged) > 0 {
			metaArg = string(newMeta)
		}
		res, err := tx.ExecContext(ctx, "UPDATE projects SET name = ?, status = ?, owner_scope = ?, metadata_json = ?, version = version + 1, updated_at = ? WHERE project_uid = ? AND version = ?",
			nextName, nextStatus, nextScope, metaArg, now, uid, p.Version)
		if err != nil {
			return fmt.Errorf("task: project meta commit %q update: %w", uid, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("task: project meta commit %q: %w", uid, ErrVersionConflict)
		}
		// The project-level event paradigm is audit row + outbox row
		// (no project_events table; pause/resume/complete follow the same
		// shape). The publisher drops the uncatalogued kind gracefully.
		if err := recordProjectAudit(ctx, tx, uid, a, "project.meta_commit", now); err != nil {
			return err
		}
		if err := insertTaskOutboxRow(ctx, tx, uid, "", "project_meta_committed", map[string]any{"project_uid": uid, "name": nextName, "status": nextStatus}, now); err != nil {
			return err
		}
		p.Name, p.Status, p.OwnerScope = nextName, nextStatus, nextScope
		p.Metadata = merged
		p.Version++
		p.UpdatedAt = now
		out = &p
		newETag = contentETag(p.MetaDocument())
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return out, newETag, nil
}

// putProjectMeta serves PUT /projects/{uid}/meta .
func (h *Handler) putProjectMeta(w http.ResponseWriter, r *http.Request) {
	ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
	if ifMatch == "" {
		// The endpoint never blind-writes.
		writeJSON(w, http.StatusPreconditionRequired, map[string]string{
			"code":    "precondition_required",
			"message": "If-Match with the project meta ETag is required",
		})
		return
	}
	var body map[string]any
	if err := decodeBodyLimit(r, &body, taskMetaCommitMaxBytes); err != nil {
		writeTaskError(w, err)
		return
	}
	if len(body) == 0 {
		writeTaskError(w, invalidRequest("task: project meta commit: body must be a non-empty JSON object"))
		return
	}
	uid, rerr := h.resolveProjectRef(r.Context(), r, r.PathValue("uid"))
	if rerr != nil {
		writeTaskError(w, rerr)
		return
	}
	if err := h.authorizeProjectAdmin(r.Context(), uid, CallerFromRequest(r)); err != nil {
		writeTaskError(w, err)
		return
	}
	p, etag, err := h.Store.CommitProjectMeta(r.Context(), uid, body, ifMatch, actorOf(r))
	if err != nil {
		if errors.Is(err, ErrProjectMetaCommitConflict) {
			writeJSON(w, http.StatusConflict, map[string]string{
				"code":    "conflict",
				"message": "project meta changed since the read; re-read, merge and retry",
			})
			return
		}
		writeTaskError(w, err)
		return
	}
	w.Header().Set("ETag", etag)
	writeJSON(w, http.StatusOK, map[string]any{"document": p.MetaDocument(), "etag": etag})
}
