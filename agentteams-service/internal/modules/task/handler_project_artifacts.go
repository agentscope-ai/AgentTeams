package task

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// R3 artifact registry read face: GET /projects/{uid}/artifacts.
//
// The registry is still work.task_artifacts; this read-only endpoint
// aggregates the project-scope declarations and the task-scope declarations
// of the project's tasks in one newest-first, offset-paginated page. Rows
// carry task_id so a caller can group by task. The path segment is the
// project UID or key (GetProjectByRef resolves both), and the read is
// project-ACL-gated with the same hiding contract as the rooms/events feeds:
// a denied read of an existing project answers 404 not_found.
//
// No write/import path is served here in R3; existing task-scoped writers
// (POST /tasks/{id}/artifacts, the completion projection) keep working
// unchanged and pick up the 0065 column defaults.

type projectArtifactsResponse struct {
	ProjectID  string     `json:"project_id"`
	Artifacts  []Artifact `json:"artifacts"`
	NextOffset *int       `json:"next_offset,omitempty"`
}

func (h *Handler) getProjectArtifacts(w http.ResponseWriter, r *http.Request) {
	ref := strings.TrimSpace(r.PathValue("uid"))
	if ref == "" {
		writeTaskError(w, invalidRequest("task: artifacts requires a project uid or key"))
		return
	}
	p, err := h.Store.GetProjectByRef(r.Context(), ref, CallerProjectRefScope(CallerFromRequest(r)))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if h.ACL != nil {
		if err := h.ACL.Authorize(r.Context(), p.UID, CallerFromRequest(r), false); err != nil {
			if errors.Is(err, ErrForbidden) {
				// hiding contract: a denied read of an existing project is
				// indistinguishable from a missing one.
				writeTaskError(w, ErrProjectNotFound)
				return
			}
			writeTaskError(w, err)
			return
		}
	}

	limit := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, perr := strconv.Atoi(raw)
		if perr != nil || n < 1 {
			writeTaskError(w, invalidRequest("task: limit must be a positive integer"))
			return
		}
		limit = n
	}
	offset := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		n, perr := strconv.Atoi(raw)
		if perr != nil || n < 0 {
			writeTaskError(w, invalidRequest("offset must be a non-negative integer"))
			return
		}
		offset = n
	}

	list, err := h.Store.ArtifactsByProject(r.Context(), p.UID, limit, offset)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	body := projectArtifactsResponse{ProjectID: p.UID, Artifacts: list}
	if len(list) == EffectiveListLimit(limit) {
		next := offset + len(list)
		body.NextOffset = &next
	}
	writeJSON(w, http.StatusOK, body)
}
