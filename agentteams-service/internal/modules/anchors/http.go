package anchors

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

// Handler exposes the anchor registry on the service's internal face.
type Handler struct {
	Store *Store
}

func (h *Handler) UpsertHTTP(w http.ResponseWriter, r *http.Request) {
	var a Anchor
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&a); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON body")
		return
	}
	if err := a.Validate(); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	out, err := h.Store.Upsert(r.Context(), a)
	if err != nil {
		switch {
		case errors.Is(err, ErrScopeTaken):
			httputil.WriteError(w, http.StatusConflict, httputil.CodeAlreadyExists,
				"pc_scope_id is already anchored to another anchor")
		default:
			// DB errors are never echoed: they can carry driver/SQL details.
			httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "anchor upsert failed")
		}
		return
	}
	httputil.WriteJSON(w, http.StatusOK, out)
}

func (h *Handler) GetHTTP(w http.ResponseWriter, r *http.Request) {
	segs := splitPath(r.URL.Path)
	if len(segs) != 2 {
		httputil.WriteError(w, http.StatusNotFound, httputil.CodeNotFound, "anchor not found")
		return
	}
	a, err := h.Store.Get(r.Context(), Type(segs[0]), segs[1])
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteError(w, http.StatusNotFound, httputil.CodeNotFound, "anchor not found")
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "anchor lookup failed")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, a)
}

func (h *Handler) ByScopeHTTP(w http.ResponseWriter, r *http.Request) {
	scopeID := r.PathValue("pc_scope_id")
	if scopeID == "" {
		httputil.WriteError(w, http.StatusNotFound, httputil.CodeNotFound, "anchor not found")
		return
	}
	a, err := h.Store.ByScope(r.Context(), scopeID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httputil.WriteError(w, http.StatusNotFound, httputil.CodeNotFound, "no anchor for this scope")
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "anchor lookup failed")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, a)
}

func splitPath(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}
