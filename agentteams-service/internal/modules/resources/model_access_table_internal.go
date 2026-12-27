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
// /internal/v1/model-access-tables/{name}.
type ModelAccessTableInternalHandler struct {
	Store ModelAccessTableStore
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
