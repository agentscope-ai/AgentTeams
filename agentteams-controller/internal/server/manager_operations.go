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
