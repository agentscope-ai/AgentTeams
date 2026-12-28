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

// managerAvatarStoragePrefix is the shared object-storage prefix for Manager
// avatars; worker and team avatars live under their own prefixes.
const managerAvatarStoragePrefix = "agentteams-config/avatars/managers/"

func managerAvatarKey(name string) string { return managerAvatarStoragePrefix + name }

// managerAvatarHandler serves the shared Manager avatar image from Controller
// OSS. Managers are platform-level resources, so writes are restricted to
// Controller admins (the same audience that may update a Manager CR); reads
// follow the Manager read scope enforced by the route middleware.
type managerAvatarHandler struct {
	resourceReader *ServiceResourceReader
	client         client.Client
	namespace      string
	oss            oss.StorageClient
}

func newManagerAvatarHandler(c client.Client, namespace string, store oss.StorageClient) *managerAvatarHandler {
	return &managerAvatarHandler{client: c, namespace: namespace, oss: store}
}

func (h *managerAvatarHandler) managerForRequest(r *http.Request) (*v1beta1.Manager, int, string) {
	name := r.PathValue("name")
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return nil, http.StatusBadRequest, "manager name is required"
	}
	if h.client == nil {
		return nil, http.StatusServiceUnavailable, "Kubernetes client unavailable"
	}
	var manager v1beta1.Manager
	if err := h.getManagerCR(r.Context(), name, &manager); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, http.StatusNotFound, "manager not found"
		}
		return nil, http.StatusInternalServerError, "read manager: " + err.Error()
	}
	return &manager, 0, ""
}

// authorizeManagerAvatarWrite mirrors Manager update scoping: only
// Controller admins may change a Manager avatar.
func authorizeManagerAvatarWrite(caller *authpkg.CallerIdentity) (int, string) {
	if caller.Role != authpkg.RoleAdmin {
		return http.StatusForbidden, "avatar update requires admin permission"
	}
	return 0, ""
}

// GetManager serves GET /api/v1/managers/{name}/avatar.
func (h *managerAvatarHandler) GetManager(w http.ResponseWriter, r *http.Request) {
	if h.oss == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "object storage unavailable")
		return
	}
	manager, status, message := h.managerForRequest(r)
	if manager == nil {
		httputil.WriteError(w, status, message)
		return
	}
	data, err := h.oss.GetObject(r.Context(), managerAvatarKey(manager.Name))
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

// PutManager serves PUT /api/v1/managers/{name}/avatar with a raw image body
// (PNG/JPEG/GIF/WebP, <= 2 MiB), stored in the shared Controller OSS.
func (h *managerAvatarHandler) PutManager(w http.ResponseWriter, r *http.Request) {
	if h.oss == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "object storage unavailable")
		return
	}
	manager, status, message := h.managerForRequest(r)
	if manager == nil {
		httputil.WriteError(w, status, message)
		return
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil {
		if status, message := authorizeManagerAvatarWrite(caller); status != 0 {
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
	if err := h.oss.PutObject(r.Context(), managerAvatarKey(manager.Name), data); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "store avatar: "+err.Error())
		return
	}
	version := avatarVersion(data)
	httputil.WriteJSON(w, http.StatusOK, avatarPutResponse{
		OK:          true,
		AvatarURL:   "/api/v1/managers/" + url.PathEscape(manager.Name) + "/avatar?v=" + version,
		Version:     version,
		ContentType: contentType,
		Size:        len(data),
	})
}

// DeleteManager serves DELETE /api/v1/managers/{name}/avatar: removes the
// shared Manager avatar. The write policy is the same as PutManager;
// deleting an unset avatar is a no-op success (idempotent).
func (h *managerAvatarHandler) DeleteManager(w http.ResponseWriter, r *http.Request) {
	if h.oss == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "object storage unavailable")
		return
	}
	manager, status, message := h.managerForRequest(r)
	if manager == nil {
		httputil.WriteError(w, status, message)
		return
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil {
		if status, message := authorizeManagerAvatarWrite(caller); status != 0 {
			httputil.WriteError(w, status, message)
			return
		}
	}
	if err := h.oss.DeleteObject(r.Context(), managerAvatarKey(manager.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		httputil.WriteError(w, http.StatusInternalServerError, "delete avatar: "+err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
