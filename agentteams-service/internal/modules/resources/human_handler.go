package resources

import (
	"net/http"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

// HumanListResponse mirrors the controller HumanListResponse.
type HumanListResponse struct {
	Humans []HumanResponse `json:"humans"`
	Total  int             `json:"total"`
}

type humanListProjection struct {
	Humans []any `json:"humans"`
	Total  int   `json:"total"`
}

// CanReadHumans: the controller authorizer has no human read case for
// scoped roles, so only admin/manager can list/get the projection.
func CanReadHumans(c *identity.Identity) bool {
	if c == nil {
		return false
	}
	return c.Role == identity.RoleAdmin || c.Role == identity.RoleManager
}

func (h *Handler) ListHumansHTTP() http.Handler { return http.HandlerFunc(h.listHumans) }
func (h *Handler) GetHumanHTTP() http.Handler   { return http.HandlerFunc(h.getHuman) }

func (h *Handler) listHumans(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "human.list", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return
	}
	if !CanReadHumans(caller) {
		h.fail(w, r, caller, "human.list", http.StatusForbidden, httputil.CodeForbidden,
			"authorization denied: only admin/manager can list humans")
		return
	}
	views, err := parseSummaryListFields(r.URL.Query().Get("fields"))
	if err != nil {
		h.fail(w, r, caller, "human.list", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	h.refreshHumans(r)
	records, err := h.Humans.ListHumans(r.Context())
	if err != nil {
		h.fail(w, r, caller, "human.list", http.StatusInternalServerError, httputil.CodeInternal, "list humans: internal error")
		return
	}
	passwordResetEnabled := r.Header.Get("X-AT-Password-Reset-Enabled") == "true"
	humans := make([]HumanResponse, 0, len(records))
	for _, rec := range records {
		humans = append(humans, rec.ResponseForRead(false, passwordResetEnabled))
	}
	if views == teamFieldsAll {
		httputil.WriteJSON(w, http.StatusOK, HumanListResponse{Humans: humans, Total: len(humans)})
		return
	}
	projected := make([]any, 0, len(humans))
	for _, human := range humans {
		projected = append(projected, human.SummaryView())
	}
	httputil.WriteJSON(w, http.StatusOK, humanListProjection{Humans: projected, Total: len(projected)})
}

func (h *Handler) getHuman(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "human.get", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return
	}
	if !CanReadHumans(caller) {
		h.fail(w, r, caller, "human.get", http.StatusForbidden, httputil.CodeForbidden,
			"authorization denied: only admin/manager can read humans")
		return
	}
	name := r.PathValue("name")
	if name == "" {
		h.fail(w, r, caller, "human.get", http.StatusBadRequest, httputil.CodeInvalidName, "human name is required")
		return
	}
	h.refreshHuman(r, name)
	rec, err := h.Humans.GetHumanByUsername(r.Context(), name)
	if err != nil {
		h.fail(w, r, caller, "human.get", http.StatusNotFound, httputil.CodeNotFound, "get human: not found")
		return
	}
	passwordResetEnabled := r.Header.Get("X-AT-Password-Reset-Enabled") == "true"
	httputil.WriteJSON(w, http.StatusOK, rec.ResponseForRead(true, passwordResetEnabled))
}
