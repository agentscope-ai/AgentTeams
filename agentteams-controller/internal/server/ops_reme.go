package server

// ReMe ops face (doc 10 §5.2): GET /api/v1/ops/reme/agents is the L1-only
// platform view of the per-agent ReMe service state. The controller forwards
// to the service internal list and returns a sanitized projection: the
// per-agent REME_API_TOKEN (authToken) is never exposed on this face.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

type opsReMeHandler struct {
	serviceURL string
	token      string
	client     *http.Client
}

func newOpsReMeHandler(serviceURL, token string) *opsReMeHandler {
	return &opsReMeHandler{
		serviceURL: trimTrailingSlash(serviceURL),
		token:      token,
		client:     &http.Client{Timeout: 15 * time.Second},
	}
}

// opsReMeAgent is the sanitized projection of one service agentView. The
// service view carries authToken (the per-agent REME_API_TOKEN); this struct
// simply does not have that field, so decoding can never forward it.
type opsReMeAgent struct {
	AgentID      string `json:"agent_id"`
	Status       string `json:"status"`
	ProcessState string `json:"process_state,omitempty"`
	Endpoint     string `json:"endpoint,omitempty"`
	ReMePort     int    `json:"reme_port,omitempty"`
	Version      int64  `json:"version"`
	PID          int    `json:"pid,omitempty"`
	Restarts     int    `json:"restarts,omitempty"`
	LastActiveAt any    `json:"last_active_at,omitempty"`
	S3Generation int64  `json:"s3_generation"`
	S3PullGen    int64  `json:"s3_pull_gen"`
}

func (h *opsReMeHandler) Agents(w http.ResponseWriter, r *http.Request) {
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil || (caller.Role != authpkg.RoleAdmin && caller.HumanPermissionLevel != 1) {
		httputil.WriteError(w, http.StatusForbidden, "the ReMe ops face is L1-only")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet,
		h.serviceURL+"/internal/v1/reme/agents", nil)
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "reme ops request failed")
		return
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	req.Header.Set("X-AT-Timestamp", time.Now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", newPushID())
	resp, err := h.client.Do(req)
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "reme agent list unavailable")
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		httputil.WriteError(w, http.StatusBadGateway,
			fmt.Sprintf("reme agent list unavailable (service HTTP %d)", resp.StatusCode))
		return
	}
	var payload struct {
		Agents []opsReMeAgent `json:"agents"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "reme agent list response unreadable")
		return
	}
	agents := payload.Agents
	if agents == nil {
		agents = []opsReMeAgent{}
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"agents": agents, "count": len(agents)})
}
