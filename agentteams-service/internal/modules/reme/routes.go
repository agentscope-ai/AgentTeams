package reme

import (
	"errors"
	"net/http"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

// Handler exposes the ReMe agent manager on the service internal face
// (mounted under internalAuth like the other /internal/v1/mem routes).
type Handler struct {
	Manager *Manager
}

// agentView is the JSON projection of one agent row. The token is included
// on purpose: these routes are internal-token-only and the controller needs
// the token to inject it into worker runtime config.
type agentView struct {
	AgentID      string `json:"agent_id"`
	WorkspaceDir string `json:"workspace_dir"`
	Endpoint     string `json:"endpoint"`
	ReMePort     int    `json:"reme_port"`
	AuthToken    string `json:"authToken"`
	Status       string `json:"status"`
	Version      int64  `json:"version"`
	ProcessState string `json:"process_state,omitempty"`
	PID          int    `json:"pid,omitempty"`
	Restarts     int    `json:"restarts,omitempty"`
	LastActiveAt any    `json:"last_active_at,omitempty"`
	S3Generation int64  `json:"s3_generation"`
	S3PullGen    int64  `json:"s3_pull_gen"`
}

func view(cfg *AgentConfig, state string, pid, restarts int) agentView {
	v := agentView{
		AgentID:      cfg.AgentID,
		WorkspaceDir: cfg.WorkspaceDir,
		Endpoint:     cfg.Endpoint,
		ReMePort:     cfg.ReMePort,
		AuthToken:    cfg.APIToken,
		Status:       cfg.Status,
		Version:      cfg.Version,
		S3Generation: cfg.S3Generation,
		S3PullGen:    cfg.S3PullGen,
	}
	if cfg.LastActiveAt != nil {
		v.LastActiveAt = cfg.LastActiveAt.UTC().Format("2006-01-02T15:04:05Z")
	}
	if state != "" {
		v.ProcessState = state
		v.PID = pid
		v.Restarts = restarts
	}
	return v
}

// ProvisionHTTP handles POST /internal/v1/reme/agents/{agentID}.
func (h *Handler) ProvisionHTTP(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("agentID")
	if id == "" {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "agentID required")
		return
	}
	cfg, err := h.Manager.Provision(r.Context(), id)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	state, pid, restarts := h.Manager.GetProcessState(id)
	httputil.WriteJSON(w, http.StatusOK, view(cfg, state, pid, restarts))
}

// GetHTTP handles GET /internal/v1/reme/agents/{agentID}.
func (h *Handler) GetHTTP(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("agentID")
	if id == "" {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "agentID required")
		return
	}
	cfg, err := h.Manager.store.Get(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		httputil.WriteError(w, http.StatusNotFound, httputil.CodeNotFound, "reme agent not provisioned")
		return
	}
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "reme agent lookup failed")
		return
	}
	state, pid, restarts := h.Manager.GetProcessState(id)
	httputil.WriteJSON(w, http.StatusOK, view(cfg, state, pid, restarts))
}

// ActivateHTTP handles POST /internal/v1/reme/agents/{agentID}/activate.
func (h *Handler) ActivateHTTP(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("agentID")
	if id == "" {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "agentID required")
		return
	}
	if err := h.Manager.Activate(r.Context(), id); err != nil {
		// The running cap is a capacity condition, not an internal fault.
		if errors.Is(err, ErrAtCapacity) {
			httputil.WriteError(w, http.StatusServiceUnavailable, httputil.CodeUpstreamUnavailable, err.Error())
			return
		}
		// Spawn failures are internal processing errors (500); a not-running
		// forward attempt is reported by the proxy with 503 instead.
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, err.Error())
		return
	}
	cfg, err := h.Manager.store.Get(r.Context(), id)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "reme agent lookup failed")
		return
	}
	state, pid, restarts := h.Manager.GetProcessState(id)
	httputil.WriteJSON(w, http.StatusOK, view(cfg, state, pid, restarts))
}

// ReclaimHTTP handles POST /internal/v1/reme/agents/{agentID}/reclaim.
func (h *Handler) ReclaimHTTP(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("agentID")
	if id == "" {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "agentID required")
		return
	}
	if err := h.Manager.Reclaim(r.Context(), id); err != nil {
		if errors.Is(err, ErrNotFound) {
			httputil.WriteError(w, http.StatusNotFound, httputil.CodeNotFound, "reme agent not provisioned")
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "reme agent reclaim failed")
		return
	}
	cfg, err := h.Manager.store.Get(r.Context(), id)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "reme agent lookup failed")
		return
	}
	state, pid, restarts := h.Manager.GetProcessState(id)
	httputil.WriteJSON(w, http.StatusOK, view(cfg, state, pid, restarts))
}

// ListHTTP handles GET /internal/v1/reme/agents.
func (h *Handler) ListHTTP(w http.ResponseWriter, r *http.Request) {
	rows, err := h.Manager.store.List(r.Context())
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "reme agent list failed")
		return
	}
	out := make([]agentView, 0, len(rows))
	for _, cfg := range rows {
		state, pid, restarts := h.Manager.GetProcessState(cfg.AgentID)
		out = append(out, view(cfg, state, pid, restarts))
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"agents": out,
		"count":  len(out),
	})
}
