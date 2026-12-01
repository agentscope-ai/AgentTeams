package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

// managerMCP serves the console operations used by the Manager MCP scripts.
// The router registers only the supported method and path combinations.
func managerMCP(deps ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if caller := authpkg.CallerFromContext(r.Context()); caller == nil || caller.Role != authpkg.RoleManager {
			httputil.WriteError(w, http.StatusForbidden, "Manager identity required")
			return
		}
		gateway, ok := deps.Gateway.(interface {
			ManageManagerMCP(context.Context, string, string, url.Values, json.RawMessage) (json.RawMessage, int, error)
		})
		if !ok {
			httputil.WriteError(w, http.StatusNotImplemented, "Manager MCP configuration unavailable")
			return
		}
		var body json.RawMessage
		if r.Method != http.MethodGet && json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body) != nil {
			httputil.WriteError(w, http.StatusBadRequest, "invalid MCP request")
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/api/v1/gateway/manager-mcp")
		result, status, err := gateway.ManageManagerMCP(r.Context(), r.Method, path, r.URL.Query(), body)
		if err != nil {
			httputil.WriteError(w, http.StatusBadGateway, "MCP gateway request failed")
			return
		}
		if status >= 300 && status < 400 {
			httputil.WriteError(w, http.StatusBadGateway, "MCP gateway session unavailable")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if json.Valid(result) {
			_, _ = w.Write(result)
		}
	}
}

// joinProjectAdmin accepts a pending invitation for the built-in administrator.
// The Manager must already belong to the room and no credential leaves Controller.
func joinProjectAdmin(deps ServerDeps, identity *TaskRoomArchiveHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller := authpkg.CallerFromContext(r.Context())
		if caller == nil || caller.Role != authpkg.RoleManager {
			httputil.WriteError(w, http.StatusForbidden, "Manager identity required")
			return
		}
		room := r.PathValue("roomId")
		if !strings.HasPrefix(room, "!") {
			httputil.WriteError(w, http.StatusBadRequest, "Matrix room ID required")
			return
		}
		if deps.MatrixClient == nil || deps.MatrixConfig.AdminUser == "" {
			httputil.WriteError(w, http.StatusServiceUnavailable, "Matrix administration unavailable")
			return
		}
		managerToken, err := identity.actorToken(r.Context(), r, caller)
		if err != nil || managerToken == "" {
			httputil.WriteError(w, http.StatusServiceUnavailable, "Manager Matrix identity unavailable")
			return
		}
		members, err := deps.MatrixClient.ListRoomMembersWithToken(r.Context(), room, managerToken)
		if err != nil {
			httputil.WriteError(w, http.StatusForbidden, "Manager room membership required")
			return
		}
		admin := deps.MatrixClient.UserID(deps.MatrixConfig.AdminUser)
		for _, member := range members {
			if member.UserID != admin {
				continue
			}
			if member.Membership == "join" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if member.Membership == "invite" {
				token, err := identity.adminToken(r.Context())
				if err != nil || token == "" || deps.MatrixClient.JoinRoom(r.Context(), room, token) != nil {
					httputil.WriteError(w, http.StatusBadGateway, "administrator could not join the project room")
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		httputil.WriteError(w, http.StatusConflict, "administrator invitation required")
	}
}
