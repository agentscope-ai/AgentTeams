package resources

import "net/http"

// refreshTeams/refreshTeam are best-effort: the controller is authoritative,
// but a transient refresh failure must not turn a readable projection into an
// error. A 404 from the controller is handled by the refresher as a tombstone.
func (h *Handler) refreshTeams(r *http.Request) {
	if h.TeamRefresh == nil {
		return
	}
	token, _ := bearerToken(r.Header.Get("Authorization"))
	if err := h.TeamRefresh.RefreshTeams(r.Context(), token); err != nil {
		h.logger().Warn("team read-through refresh failed", "err", err)
	}
}

func (h *Handler) refreshTeam(r *http.Request, name string) {
	if h.TeamRefresh == nil {
		return
	}
	token, _ := bearerToken(r.Header.Get("Authorization"))
	if err := h.TeamRefresh.RefreshTeam(r.Context(), name, token); err != nil {
		h.logger().Warn("team read-through refresh failed", "team", name, "err", err)
	}
}

func (h *Handler) refreshHumans(r *http.Request) {
	if h.HumanRefresh == nil {
		return
	}
	token, _ := bearerToken(r.Header.Get("Authorization"))
	if err := h.HumanRefresh.RefreshHumans(r.Context(), token); err != nil {
		h.logger().Warn("human read-through refresh failed", "err", err)
	}
}

func (h *Handler) refreshHuman(r *http.Request, name string) {
	if h.HumanRefresh == nil {
		return
	}
	token, _ := bearerToken(r.Header.Get("Authorization"))
	if err := h.HumanRefresh.RefreshHuman(r.Context(), name, token); err != nil {
		h.logger().Warn("human read-through refresh failed", "human", name, "err", err)
	}
}

func (h *Handler) refreshManagers(r *http.Request) {
	if h.ManagerRefresh == nil {
		return
	}
	token, _ := bearerToken(r.Header.Get("Authorization"))
	if err := h.ManagerRefresh.RefreshManagers(r.Context(), token); err != nil {
		h.logger().Warn("manager read-through refresh failed", "err", err)
	}
}

func (h *Handler) refreshManager(r *http.Request, name string) {
	if h.ManagerRefresh == nil {
		return
	}
	token, _ := bearerToken(r.Header.Get("Authorization"))
	if err := h.ManagerRefresh.RefreshManager(r.Context(), name, token); err != nil {
		h.logger().Warn("manager read-through refresh failed", "manager", name, "err", err)
	}
}
