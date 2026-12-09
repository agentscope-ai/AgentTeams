package task

import (
	"net/http"
	"strconv"
)

func (h *Handler) createLegacyImport(w http.ResponseWriter, r *http.Request) {
	if h.ACL != nil && !CallerFromRequest(r).IsAdmin() {
		writeTaskError(w, ErrForbidden)
		return
	}
	var body struct {
		Source     string         `json:"source"`
		Scope      string         `json:"scope"`
		Path       string         `json:"path"`
		SHA256     string         `json:"sha256"`
		DirName    string         `json:"dir_name"`
		ProjectUID string         `json:"project_uid"`
		DryRun     bool           `json:"dry_run"`
		Meta       map[string]any `json:"meta"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	rep, err := h.Store.ImportLegacyProject(r.Context(), LegacyImportRequest{
		Source: body.Source, Scope: body.Scope, Path: body.Path, SHA256: body.SHA256,
		DirName: body.DirName, ProjectUID: body.ProjectUID, Meta: body.Meta, DryRun: body.DryRun,
	}, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (h *Handler) listLegacyImports(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := h.Store.ListImportBatches(r.Context(), limit)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"batches": list})
}

func (h *Handler) getLegacyImport(w http.ResponseWriter, r *http.Request) {
	b, err := h.Store.GetImportBatch(r.Context(), r.PathValue("id"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (h *Handler) rollbackLegacyImport(w http.ResponseWriter, r *http.Request) {
	if h.ACL != nil && !CallerFromRequest(r).IsAdmin() {
		writeTaskError(w, ErrForbidden)
		return
	}
	id := r.PathValue("id")
	if err := h.Store.RollbackImportBatch(r.Context(), id, actorOf(r)); err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"batch_id": id, "status": "rolled_back"})
}

func (h *Handler) listLegacyImportConflicts(w http.ResponseWriter, r *http.Request) {
	rows, err := h.Store.DB.QueryContext(r.Context(), "SELECT entity_type, entity_id, field, COALESCE(legacy_value,''), COALESCE(live_value,''), resolution FROM import_conflicts WHERE batch_id = ? ORDER BY entity_id, field", r.PathValue("id"))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	defer rows.Close()
	out := []map[string]string{}
	for rows.Next() {
		var entity, id, field, legacy, live, resolution string
		if err := rows.Scan(&entity, &id, &field, &legacy, &live, &resolution); err != nil {
			writeTaskError(w, err)
			return
		}
		out = append(out, map[string]string{"entity_type": entity, "entity_id": id, "field": field, "legacy_value": legacy, "live_value": live, "resolution": resolution})
	}
	if err := rows.Err(); err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"conflicts": out})
}
