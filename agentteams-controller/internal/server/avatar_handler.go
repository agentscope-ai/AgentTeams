package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Worker avatars are shared through Controller-owned object storage
// (agentteams-config/avatars/workers/<name>) and mirrored to the Worker's
// Matrix profile so Element/workbench clients see the same image. Dashboard
// previously kept agent avatars in local files only; these endpoints make the
// stored image the single source of truth.
const (
	avatarMaxBytes      = 2 << 20
	avatarStoragePrefix = "agentteams-config/avatars/workers/"
)

type avatarTokenProvider interface {
	AgentMatrixToken(ctx context.Context, kind, name string) (string, error)
}

// workerAvatarHandler serves the shared Worker avatar image. It deliberately uses
// the Worker's own Matrix access token (from the credential store) for the
// media upload + profile update; Controller never needs appservice
// impersonation to change another user's profile.
type workerAvatarHandler struct {
	client          client.Client
	namespace       string
	oss             oss.StorageClient
	matrixServerURL string
	tokens          avatarTokenProvider
	httpClient      *http.Client
}

func newWorkerAvatarHandler(c client.Client, namespace string, store oss.StorageClient, matrixServerURL string, tokens avatarTokenProvider) *workerAvatarHandler {
	return &workerAvatarHandler{
		client:          c,
		namespace:       namespace,
		oss:             store,
		matrixServerURL: strings.TrimRight(matrixServerURL, "/"),
		tokens:          tokens,
		httpClient:      &http.Client{Timeout: 15 * time.Second},
	}
}

type avatarPutResponse struct {
	OK           bool   `json:"ok"`
	AvatarURL    string `json:"avatarUrl"`
	Version      string `json:"version"`
	MatrixSynced bool   `json:"matrixSynced"`
	MatrixError  string `json:"matrixError,omitempty"`
	ContentType  string `json:"contentType"`
	Size         int    `json:"size"`
}

func avatarKey(name string) string { return avatarStoragePrefix + name }

func avatarVersion(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// avatarContentType validates the image by magic bytes. The client-provided
// Content-Type is not trusted; only formats browsers can render are accepted.
func avatarContentType(data []byte) string {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "image/png"
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg"
	case len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a"):
		return "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

func avatarFileExtension(contentType string) string {
	switch contentType {
	case "image/png":
		return "png"
	case "image/jpeg":
		return "jpg"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	}
	return "bin"
}

func (h *workerAvatarHandler) workerForRequest(r *http.Request) (*v1beta1.Worker, int, string) {
	name := r.PathValue("name")
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return nil, http.StatusBadRequest, "worker name is required"
	}
	if h.client == nil {
		return nil, http.StatusServiceUnavailable, "Kubernetes client unavailable"
	}
	var worker v1beta1.Worker
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, http.StatusNotFound, "worker not found"
		}
		return nil, http.StatusInternalServerError, "read worker: " + err.Error()
	}
	return &worker, 0, ""
}

// GetWorker serves GET /api/v1/workers/{name}/avatar. Scoped readers are
// restricted to workers they can already read (team or L3 assignment);
// existence outside that scope is hidden as 404, matching GetWorker.
func (h *workerAvatarHandler) GetWorker(w http.ResponseWriter, r *http.Request) {
	if h.oss == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "object storage unavailable")
		return
	}
	worker, status, message := h.workerForRequest(r)
	if worker == nil {
		httputil.WriteError(w, status, message)
		return
	}
	caller := authpkg.CallerFromContext(r.Context())
	if caller != nil && (caller.Role == authpkg.RoleTeamLeader || caller.Role == authpkg.RoleHuman) {
		team := worker.Annotations[v1beta1.AnnotationWorkerTeamName]
		if found, _, ok, err := findTeamMember(r.Context(), h.client, h.namespace, worker.Name); err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "resolve worker team: "+err.Error())
			return
		} else if ok {
			team = found.Name
		}
		if !caller.WorkerReadable(team, worker.Name) {
			httputil.WriteError(w, http.StatusNotFound, "worker not found")
			return
		}
	}
	data, err := h.oss.GetObject(r.Context(), avatarKey(worker.Name))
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

func ifNoneMatch(header, etag string) bool {
	header = strings.TrimSpace(header)
	if header == "*" {
		return true
	}
	for _, part := range strings.Split(header, ",") {
		if strings.TrimSpace(part) == etag {
			return true
		}
	}
	return false
}

// PutWorker serves PUT /api/v1/workers/{name}/avatar with a raw image body
// (PNG/JPEG/GIF/WebP, <= 2 MiB). The avatar is always persisted to shared
// storage; Matrix profile sync is best-effort and reported via matrixSynced,
// so a temporary Matrix/credential failure does not lose the uploaded image.
func (h *workerAvatarHandler) PutWorker(w http.ResponseWriter, r *http.Request) {
	if h.oss == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "object storage unavailable")
		return
	}
	worker, status, message := h.workerForRequest(r)
	if worker == nil {
		httputil.WriteError(w, status, message)
		return
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil {
		if status, message := h.authorizeWorkerAvatarWrite(r.Context(), caller, worker); status != 0 {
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
	if err := h.oss.PutObject(r.Context(), avatarKey(worker.Name), data); err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "store avatar: "+err.Error())
		return
	}
	version := avatarVersion(data)
	response := avatarPutResponse{
		OK:          true,
		AvatarURL:   "/api/v1/workers/" + url.PathEscape(worker.Name) + "/avatar?v=" + version,
		Version:     version,
		ContentType: contentType,
		Size:        len(data),
	}
	synced, syncErr := h.syncWorkerAvatar(r.Context(), worker, contentType, data)
	response.MatrixSynced = synced
	if syncErr != nil {
		response.MatrixError = syncErr.Error()
	}
	httputil.WriteJSON(w, http.StatusOK, response)
}

// DeleteWorker serves DELETE /api/v1/workers/{name}/avatar: removes the
// shared Worker avatar. The write policy is the same as PutWorker; deleting
// an unset avatar is a no-op success (idempotent), so clients can safely
// reset to the letter fallback. The Matrix profile avatar is not cleared:
// the profile pointer is managed by the harness and may point elsewhere.
func (h *workerAvatarHandler) DeleteWorker(w http.ResponseWriter, r *http.Request) {
	if h.oss == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "object storage unavailable")
		return
	}
	worker, status, message := h.workerForRequest(r)
	if worker == nil {
		httputil.WriteError(w, status, message)
		return
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil {
		if status, message := h.authorizeWorkerAvatarWrite(r.Context(), caller, worker); status != 0 {
			httputil.WriteError(w, status, message)
			return
		}
	}
	if err := h.oss.DeleteObject(r.Context(), avatarKey(worker.Name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		httputil.WriteError(w, http.StatusInternalServerError, "delete avatar: "+err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// authorizeWorkerAvatarWrite mirrors Worker update scoping. Platform/L1
// admins may change any Worker; an L2 human may change only a Worker that is
// a member of one of their accessible teams. Out-of-scope Workers are hidden
// as 404 (the same anti-probing rule as UpdateWorker). Team leaders, workers
// and read-only L3 humans cannot change avatars.
func (h *workerAvatarHandler) authorizeWorkerAvatarWrite(ctx context.Context, caller *authpkg.CallerIdentity, worker *v1beta1.Worker) (int, string) {
	if caller.Role == authpkg.RoleAdmin {
		return 0, ""
	}
	if caller.Role != authpkg.RoleHuman || caller.HumanPermissionLevel != 2 {
		return http.StatusForbidden, "avatar update requires admin or team owner permission"
	}
	team, _, ok, err := findTeamMember(ctx, h.client, h.namespace, worker.Name)
	if err != nil {
		return http.StatusInternalServerError, "resolve worker team: " + err.Error()
	}
	if !ok || !caller.TeamMatches(team.Name) {
		return http.StatusNotFound, "worker: not found"
	}
	return 0, ""
}

// syncWorkerAvatar uploads the image with the Worker's own Matrix token and
// sets its profile avatar_url. Missing credentials or an unavailable Matrix
// server are reported as a warning, not as a storage failure.
func (h *workerAvatarHandler) syncWorkerAvatar(ctx context.Context, worker *v1beta1.Worker, contentType string, data []byte) (bool, error) {
	if h.matrixServerURL == "" {
		return false, fmt.Errorf("Matrix server URL is not configured")
	}
	if h.tokens == nil {
		return false, fmt.Errorf("worker Matrix credentials provider is unavailable")
	}
	if worker.Status.MatrixUserID == "" {
		return false, fmt.Errorf("worker Matrix user ID is not available")
	}
	token, err := h.tokens.AgentMatrixToken(ctx, "worker", worker.Name)
	if err != nil {
		return false, fmt.Errorf("load worker Matrix credentials: %w", err)
	}
	if token == "" {
		return false, fmt.Errorf("worker Matrix credentials are empty")
	}
	mxc, err := h.uploadMatrixMedia(ctx, token, contentType, data)
	if err != nil {
		return false, err
	}
	if err := h.setMatrixAvatarURL(ctx, token, worker.Status.MatrixUserID, mxc); err != nil {
		return false, err
	}
	return true, nil
}

func (h *workerAvatarHandler) uploadMatrixMedia(ctx context.Context, token, contentType string, data []byte) (string, error) {
	filename := "avatar." + avatarFileExtension(contentType)
	target := h.matrixServerURL + "/_matrix/media/v3/upload?filename=" + url.QueryEscape(filename)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("build media upload request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", contentType)
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload worker avatar to Matrix: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("Matrix media upload rejected (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var upload struct {
		ContentURI string `json:"content_uri"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&upload); err != nil {
		return "", fmt.Errorf("decode Matrix media upload: %w", err)
	}
	if !strings.HasPrefix(upload.ContentURI, "mxc://") {
		return "", fmt.Errorf("Matrix media upload returned no content URI")
	}
	return upload.ContentURI, nil
}

func (h *workerAvatarHandler) setMatrixAvatarURL(ctx context.Context, token, userID, avatarURL string) error {
	target := h.matrixServerURL + "/_matrix/client/v3/profile/" + url.PathEscape(userID) + "/avatar_url"
	body, err := json.Marshal(map[string]string{"avatar_url": avatarURL})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build Matrix profile request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("set worker Matrix avatar: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("Matrix profile update rejected (%d): %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}
