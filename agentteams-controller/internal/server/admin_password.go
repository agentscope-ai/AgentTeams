package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/credentials"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

func adminPasswordHandler(rotation *credentials.AdminPasswordRotation, username string, method string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		caller := authpkg.CallerFromContext(r.Context())
		if caller == nil || caller.Role != authpkg.RoleAdmin {
			httputil.WriteError(w, http.StatusForbidden, "administrator access required")
			return
		}
		if rotation == nil {
			if method == http.MethodGet {
				httputil.WriteJSON(w, http.StatusOK, map[string]bool{"available": false})
			} else {
				httputil.WriteError(w, http.StatusConflict, "administrator password change is unavailable for this deployment")
			}
			return
		}
		if method == http.MethodGet {
			pending, err := rotation.Pending(r.Context())
			if err != nil {
				httputil.WriteError(w, http.StatusServiceUnavailable, "administrator credential is unavailable")
				return
			}
			httputil.WriteJSON(w, http.StatusOK, map[string]any{"available": true, "username": username, "pending": pending, "managerRestartRequired": false})
			return
		}

		var input struct {
			Current string `json:"currentPassword"`
			Next    string `json:"newPassword"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		var extra any
		if decoder.Decode(&input) != nil || decoder.Decode(&extra) != io.EOF ||
			input.Current == "" || input.Current == input.Next || utf8.RuneCountInString(input.Next) < 8 ||
			utf8.RuneCountInString(input.Next) > 128 || strings.TrimSpace(input.Next) == "" ||
			strings.ContainsAny(input.Next, "\x00\r\n") {
			httputil.WriteError(w, http.StatusBadRequest, "supply the current password and a different new password of 8–128 characters")
			return
		}
		// Once the change starts, a browser disconnect must not interrupt it.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), credentials.AdminPasswordTimeout)
		defer cancel()
		switch err := rotation.Rotate(ctx, input.Current, input.Next); {
		case err == nil:
			httputil.WriteJSON(w, http.StatusOK, map[string]bool{"changed": true})
		case errors.Is(err, credentials.ErrInvalidAdminPassword):
			httputil.WriteError(w, http.StatusForbidden, "current administrator password was rejected")
		case errors.Is(err, credentials.ErrAdminPasswordBusy):
			httputil.WriteError(w, http.StatusConflict, credentials.ErrAdminPasswordBusy.Error())
		case errors.Is(err, credentials.ErrAdminPasswordPending):
			httputil.WriteError(w, http.StatusServiceUnavailable, credentials.ErrAdminPasswordPending.Error())
		default:
			httputil.WriteError(w, http.StatusServiceUnavailable, "administrator password change is currently unavailable")
		}
	}
}
