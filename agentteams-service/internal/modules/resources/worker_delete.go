package resources

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

// deleteWorker is the R2-5 native DELETE. It writes the tombstone and
// deprovision outbox row in one store transaction; the controller's internal
// deprovision endpoint is called asynchronously by the dispatcher.
func (h *Handler) deleteWorker(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "worker.delete", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return
	}
	if !CanDelete(caller) {
		h.fail(w, r, caller, "worker.delete", http.StatusForbidden, httputil.CodeForbidden,
			fmt.Sprintf("authorization denied: %s cannot delete workers", caller.Role))
		return
	}
	name := r.PathValue("name")
	if name == "" {
		h.fail(w, r, caller, "worker.delete", http.StatusBadRequest, httputil.CodeInvalidName, "worker name is required")
		return
	}
	if h.Memberships != nil {
		membership, err := h.Memberships.GetWorkerMembership(r.Context(), name)
		if err != nil {
			h.logger().Error("delete worker membership lookup failed",
				"worker", name, "err", err, "request_id", httputil.RequestID(r))
			h.fail(w, r, caller, "worker.delete", http.StatusInternalServerError, httputil.CodeInternal, "delete worker: internal error")
			return
		}
		if membership != nil {
			h.fail(w, r, caller, "worker.delete", http.StatusConflict, httputil.CodeAlreadyExists,
				fmt.Sprintf("worker is a member of team %s; remove via PUT/DELETE /api/v1/teams/%s", membership.TeamSlug, membership.TeamSlug))
			return
		}
	}

	for attempt := 0; attempt < 2; attempt++ {
		cur, err := h.Store.Get(r.Context(), name)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				h.fail(w, r, caller, "worker.delete", http.StatusNotFound, httputil.CodeNotFound, "delete worker: not found")
				return
			}
			h.logger().Error("delete worker read failed", "worker", name, "err", err, "request_id", httputil.RequestID(r))
			h.fail(w, r, caller, "worker.delete", http.StatusInternalServerError, httputil.CodeInternal, "delete worker: internal error")
			return
		}
		err = h.Store.SoftDelete(r.Context(), name, cur.Version, h.auditMeta(r, caller, "worker.delete"))
		if err == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if errors.Is(err, ErrConflict) && attempt == 0 {
			continue
		}
		if errors.Is(err, ErrConflict) {
			h.fail(w, r, caller, "worker.delete", http.StatusConflict, httputil.CodeAlreadyExists, "delete worker: concurrent update")
			return
		}
		if errors.Is(err, ErrNotFound) {
			h.fail(w, r, caller, "worker.delete", http.StatusNotFound, httputil.CodeNotFound, "delete worker: not found")
			return
		}
		h.logger().Error("delete worker failed", "worker", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "worker.delete", http.StatusInternalServerError, httputil.CodeInternal, "delete worker: internal error")
		return
	}
}
