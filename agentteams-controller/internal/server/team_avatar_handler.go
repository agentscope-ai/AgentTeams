package server

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// teamAvatarStoragePrefix is the shared object-storage prefix for Team avatars;
// worker avatars live under avatarStoragePrefix.
const teamAvatarStoragePrefix = "agentteams-config/avatars/teams/"

func teamAvatarKey(name string) string { return teamAvatarStoragePrefix + name }

// teamAvatarHandler serves the shared Team avatar image from Controller OSS.
// A Team row previously reused its Leader's Worker avatar; a Team now owns its
// own image. Team avatar writes are limited to Controller admins and the L2
// humans whose accessibleTeams include the Team (the same audience that may
// update the Team's workers); reads follow the Team read scope.
type teamAvatarHandler struct {
	client    client.Client
	namespace string
	oss       oss.StorageClient
}

func newTeamAvatarHandler(c client.Client, namespace string, store oss.StorageClient) *teamAvatarHandler {
	return &teamAvatarHandler{client: c, namespace: namespace, oss: store}
}

func (h *teamAvatarHandler) teamForRequest(r *http.Request) (*v1beta1.Team, int, string) {
	name := r.PathValue("name")
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return nil, http.StatusBadRequest, "team name is required"
	}
	if h.client == nil {
		return nil, http.StatusServiceUnavailable, "Kubernetes client unavailable"
	}
	var team v1beta1.Team
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &team); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, http.StatusNotFound, "team not found"
		}
		return nil, http.StatusInternalServerError, "read team: " + err.Error()
	}
	return &team, 0, ""
}

// teamCallerMatches reports whether a scoped caller may access the Team: humans
// and Team Leaders only reach Teams in their own scope (Team CR name or its
// effective Team name); admins, managers, workers and worker-scoped L3 humans
// read avatars without a Team restriction.
func teamCallerMatches(caller *authpkg.CallerIdentity, team *v1beta1.Team) bool {
	if caller == nil || caller.Role == authpkg.RoleAdmin || caller.Role == authpkg.RoleManager {
		return true
	}
	if caller.IsWorkerScoped() {
		return true
	}
	if caller.Role != authpkg.RoleHuman && caller.Role != authpkg.RoleTeamLeader {
		return true
	}
	if caller.TeamMatches(team.Name) {
		return true
	}
	return team.Spec.TeamName != "" && caller.TeamMatches(team.Spec.TeamName)
}

// authorizeTeamAvatarWrite mirrors the Worker avatar write policy: admins may
// change any Team avatar; an L2 human may change a Team in its accessibleTeams.
// Other identities (Team Leaders, workers, L3 humans, L1 humans) cannot write.
// Out-of-scope Teams are hidden as 404, matching the team read surface.
func authorizeTeamAvatarWrite(caller *authpkg.CallerIdentity, team *v1beta1.Team) (int, string) {
	if caller.Role == authpkg.RoleAdmin {
		return 0, ""
	}
	if caller.Role != authpkg.RoleHuman || caller.HumanPermissionLevel != 2 {
		return http.StatusForbidden, "avatar update requires admin or team owner permission"
	}
	if !teamCallerMatches(caller, team) {
		return http.StatusNotFound, "team: not found"
	}
	return 0, ""
}

// GetTeam serves GET /api/v1/teams/{name}/avatar.
func (h *teamAvatarHandler) GetTeam(w http.ResponseWriter, r *http.Request) {
	if h.oss == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "object storage unavailable")
		return
	}
	team, status, message := h.teamForRequest(r)
	if team == nil {
		httputil.WriteError(w, status, message)
		return
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil && !teamCallerMatches(caller, team) {
		httputil.WriteError(w, http.StatusNotFound, "team not found")
		return
	}
	data, err := h.oss.GetObject(r.Context(), teamAvatarKey(team.Name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			httputil.WriteError(w, http.StatusNotFound, "avatar not set")
			return
		}
		httputil.WriteError(w, http.StatusInternalServerError, "read avatar: "+err.Error())
		return
	}
	contentType := avatarContentType(data)
	if contentType == "" {
		httputil.WriteError(w, http.StatusInternalServerError, "stored avatar is not a supported image")
		return
	}
	version := avatarVersion(data)
	etag := `"` + version + `"`
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "private, max-age=0, must-revalidate")
	w.Header().Set("ETag", etag)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if ifNoneMatch(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// PutTeam serves PUT /api/v1/teams/{name}/avatar with a raw image body
// (PNG/JPEG/GIF/WebP, <= 2 MiB), stored in the shared Controller OSS.
func (h *teamAvatarHandler) PutTeam(w http.ResponseWriter, r *http.Request) {
	if h.oss == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "object storage unavailable")
		return
	}
	team, status, message := h.teamForRequest(r)
	if team == nil {
		httputil.WriteError(w, status, message)
		return
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil {
		if status, message := authorizeTeamAvatarWrite(caller, team); status != 0 {
			httputil.WriteError(w, status, message)
			return
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, avatarMaxBytes+1)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			httputil.WriteError(w, http.StatusRequestEntityTooLarge, "avatar must be at most 2 MiB")
			return
		}
		httputil.WriteError(w, http.StatusBadRequest, "read avatar: "+err.Error())
		return
	}
	if len(data) == 0 {
		httputil.WriteError(w, http.StatusBadRequest, "avatar body is required")
		return
	}
	if len(data) > avatarMaxBytes {
		httputil.WriteError(w, http.StatusRequestEntityTooLarge, "avatar must be at most 2 MiB")
		return
	}
	contentType := avatarContentType(data)
	if contentType == "" {
		httputil.WriteError(w, http.StatusUnsupportedMediaType, "avatar must be PNG, JPEG, GIF or WebP")
		return
	}
	if err := h.oss.PutObject(r.Context(), teamAvatarKey(team.Name), data); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "store avatar: "+err.Error())
		return
	}
	version := avatarVersion(data)
	httputil.WriteJSON(w, http.StatusOK, avatarPutResponse{
		OK:          true,
		AvatarURL:   "/api/v1/teams/" + url.PathEscape(team.Name) + "/avatar?v=" + version,
		Version:     version,
		ContentType: contentType,
		Size:        len(data),
	})
}

// DeleteTeam serves DELETE /api/v1/teams/{name}/avatar: removes the shared
// Team avatar. The write policy is the same as PutTeam; deleting an unset
// avatar is a no-op success (idempotent), so clients can safely reset to the
// Leader-avatar / letter fallback.
func (h *teamAvatarHandler) DeleteTeam(w http.ResponseWriter, r *http.Request) {
	if h.oss == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "object storage unavailable")
		return
	}
	team, status, message := h.teamForRequest(r)
	if team == nil {
		httputil.WriteError(w, status, message)
		return
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil {
		if status, message := authorizeTeamAvatarWrite(caller, team); status != 0 {
			httputil.WriteError(w, status, message)
			return
		}
	}
	if err := h.oss.DeleteObject(r.Context(), teamAvatarKey(team.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		httputil.WriteError(w, http.StatusInternalServerError, "delete avatar: "+err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
