package resources

// Controller-facing internal read of a service-owned model access table
// (R3-1).
//
// The public /api/v1/model-access-tables request path is authenticated with a
// public bearer token. The controller also needs the table spec for its own
// indirect grant resolution (the /api/v1/model-access preview, Human write
// validation and model-changing worker/CLI checks) while it holds only its
// internal token. This route exposes the same read on the trusted internal
// contract, mounted behind httpapi.InternalAuth; it performs no caller
// authorization of its own because the shared internal token already means
// "the controller", and the table content is a grant definition, not
// per-caller data.

import (
	"errors"
	"net/http"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

// ModelAccessTableInternalHandler serves GET
// /internal/v1/model-access-tables and /internal/v1/model-access-tables/{name}.
type ModelAccessTableInternalHandler struct {
	Store ModelAccessTableStore
}

// ListHTTP serves the internal list read (R3-2 P5): the controller's
// ListModelAccessTables handler reads the same rows through the internal
// face instead of the CRD projection when a service reader is configured.
// Same body shape as the public list.
func (h *ModelAccessTableInternalHandler) ListHTTP() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		records, err := h.Store.ListModelAccessTables(r.Context())
		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "list model access tables: internal error")
			return
		}
		out := make([]ModelAccessTableResponse, 0, len(records))
		for _, rec := range records {
			out = append(out, rec.Response())
		}
		httputil.WriteJSON(w, http.StatusOK, ModelAccessTableListResponse{Tables: out, Total: len(out)})
	}
}

// GetHTTP serves the internal read. The route is mounted behind
// httpapi.InternalAuth in the service bootstrap.
func (h *ModelAccessTableInternalHandler) GetHTTP() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if name == "" {
			httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidName, "table name is required")
			return
		}
		rec, err := h.Store.GetModelAccessTable(r.Context(), name)
		if errors.Is(err, ErrNotFound) {
			httputil.WriteError(w, http.StatusNotFound, httputil.CodeNotFound, "model access table not found")
			return
		}
		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "get model access table: internal error")
			return
		}
		// Same body shape as the public GET: name + inline surfaces.
		httputil.WriteJSON(w, http.StatusOK, rec.Response())
	}
}
