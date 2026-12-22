package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

type roomTokens struct {
	Input   int64 `json:"input"`
	Output  int64 `json:"output"`
	Cached  int64 `json:"cached"`
	Turns   int64 `json:"turns"`
	Updated int64 `json:"updated"`
}

func (h *chatContextHandler) roomUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	caller := auth.CallerFromContext(r.Context())
	bearer := requestBearerToken(r)
	room := r.URL.Query().Get("room_id")
	if caller == nil || caller.MatrixUserID == "" || bearer == "" || caller.IsWorkerScoped() || (caller.Role != auth.RoleHuman && caller.Role != auth.RoleAdmin) || h.members == nil {
		httputil.WriteError(w, 403, "Matrix user required")
		return
	}
	if !strings.HasPrefix(room, "!") || len(room) > 255 || strings.ContainsAny(room, " /\\\r\n\t") {
		httputil.WriteError(w, 400, "invalid room")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	members, err := h.members(ctx, room, bearer)
	joined := false
	for _, m := range members {
		if m.Membership == "join" && m.UserID == caller.MatrixUserID {
			joined = true
			break
		}
	}
	if err != nil || !joined {
		httputil.WriteError(w, 403, "joined room required")
		return
	}
	key := sha256.Sum256([]byte(room))
	data, err := os.ReadFile(filepath.Join("/run/agentteams-usage", hex.EncodeToString(key[:])+".json"))
	var u roomTokens
	if err != nil || json.Unmarshal(data, &u) != nil || u.Input < 0 || u.Output < 0 || u.Input > 1<<60 || u.Output > 1<<60 || u.Cached < 0 || u.Cached > u.Input || u.Turns < 1 || u.Updated < 1 {
		httputil.WriteError(w, 404, "usage unavailable")
		return
	}
	httputil.WriteJSON(w, 200, u)
}
