package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskblob"
)

type taskFileResource struct {
	ArtifactID string `json:"artifactId,omitempty"`
	Name       string `json:"name"`
	Kind       string `json:"kind,omitempty"`
	Version    string `json:"version"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256,omitempty"`
	Sensitive  bool   `json:"sensitive,omitempty"`
}

// GetTaskFiles exposes declared task outputs by task-local name. Legacy storage
// paths are resolved only here, never supplied or reconstructed by the caller.
func (h *TaskHandler) GetTaskFiles(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !isSafeTaskID(id) {
		writeError(w, http.StatusBadRequest, "invalid task id")
		return
	}
	metaKey, _, ok := h.resolveTaskMetaCommitKey(w, r, id)
	if !ok {
		return
	}
	body, _, err := h.taskState.ReadTask(r.Context(), metaKey)
	var record map[string]json.RawMessage
	var taskID string
	if err != nil || json.Unmarshal(body, &record) != nil || json.Unmarshal(record["task_id"], &taskID) != nil || taskID != id {
		writeError(w, http.StatusServiceUnavailable, "task files unavailable")
		return
	}
	catalog, catalogErr := resolveTaskFileCatalog(metaKey, id, record)
	if catalogErr != nil {
		writeError(w, 503, catalogErr.Error())
		return
	}
	name := r.URL.Query().Get("name")
	if identity := r.URL.Query().Get("artifactId"); strings.HasPrefix(identity, mainInputRef) {
		if caller := authpkg.CallerFromContext(r.Context()); caller == nil ||
			(caller.Role == authpkg.RoleWorker && !h.mainInputAssignee(r, record["tasks"], caller)) {
			writeError(w, 404, "task input not found")
			return
		}
		prefix := mainInputPrefix(body, candidateTeam(metaKey), id)
		decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(identity, mainInputRef))
		if prefix == "" || err != nil || !validTaskFileName(string(decoded)) || (name != "" && name != string(decoded)) || r.URL.Query().Get("version") == "" {
			writeError(w, 404, "task input not found")
			return
		}
		name = string(decoded)
		delete(catalog.published, name)
		catalog.keys[name] = prefix + name
	} else if identity != "" {
		artifact, exists := catalog.index.Artifacts[identity]
		if !exists || (name != "" && name != artifact.Name) {
			writeError(w, 404, "task artifact not found")
			return
		}
		if artifact.ArtifactID != identity || !validTaskFileName(artifact.Name) || !validArtifactDigest(artifact.SHA256) || artifact.Version != artifact.SHA256 {
			writeError(w, 503, "invalid task file reference")
			return
		}
		name = artifact.Name
		catalog.keys[name], catalog.published[name] = path.Dir(metaKey)+"/artifacts/"+artifact.SHA256, artifact
	}
	if name == "" {
		files, err := h.taskFileResources(r.Context(), metaKey, id, record)
		if err != nil {
			writeError(w, 503, err.Error())
			return
		}

		httputil.WriteJSON(w, http.StatusOK, struct {
			TaskID string             `json:"taskId"`
			Files  []taskFileResource `json:"files"`
		}{TaskID: id, Files: files})
		return
	}
	key, exists := catalog.keys[name]
	if !exists {
		writeError(w, http.StatusNotFound, "task file not found")
		return
	}
	meta, err := h.oss.StatMeta(r.Context(), key)
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "task file not found")
		return
	}
	if err != nil || meta.ETag == "" {
		writeError(w, http.StatusServiceUnavailable, "task file version unavailable")
		return
	}
	storageVersion := httputil.BareETag(meta.ETag)
	version := storageVersion
	if artifact, exists := catalog.published[name]; exists {
		if artifact.Size != meta.Size {
			writeError(w, 503, "artifact size verification failed")
			return
		}
		version = artifact.Version
	}
	if expected := r.URL.Query().Get("version"); expected != "" && expected != version {
		writeError(w, http.StatusConflict, "task file version changed")
		return
	}
	// Published artifacts remain readable when the upload limit is lowered.
	_, published := catalog.published[name]
	if !published && r.URL.Query().Get("view") != "text" {
		policy, err := filePolicy(r.Context(), h.oss)
		if err != nil {
			writeError(w, 503, err.Error())
			return
		}
		if meta.Size > policy.MaxBytes {
			writeError(w, 413, "task file exceeds download limit")
			return
		}
	}
	if meta.Size < 0 || (meta.Size > taskblob.MaxSinglePut && r.URL.Query().Get("view") != "text") {
		writeError(w, http.StatusRequestEntityTooLarge, "task file exceeds download limit")
		return
	}
	reader, supported := h.oss.(oss.RangeReader)
	if !supported {
		writeError(w, http.StatusServiceUnavailable, "versioned task file reads unavailable")
		return
	}
	start, length := int64(0), int64(-1)
	textView := r.URL.Query().Get("view") == "text"
	if view := r.URL.Query().Get("view"); view != "" && !textView {
		writeError(w, http.StatusBadRequest, "invalid task file view")
		return
	}
	if textView {
		length = 32768
		for parameter, target := range map[string]*int64{"offset": &start, "limit": &length} {
			if value := r.URL.Query().Get(parameter); value != "" {
				parsed, err := strconv.ParseInt(value, 10, 64)
				if err != nil || parsed < 0 {
					writeError(w, http.StatusBadRequest, "invalid text range")
					return
				}
				*target = parsed
			}
		}
		if length < 4 || length > 32768 || start > meta.Size {
			writeError(w, http.StatusBadRequest, "text limit must be 4..32768 bytes and offset within the file")
			return
		}
		if start > 0 && r.URL.Query().Get("version") == "" {
			writeError(w, http.StatusBadRequest, "version is required to continue a text read")
			return
		}
	}
	var stream io.ReadCloser
	if start == meta.Size {
		stream = io.NopCloser(bytes.NewReader(nil))
	} else {
		stream, err = reader.OpenRange(r.Context(), key, start, length, storageVersion)
	}
	if errors.Is(err, oss.ErrPreconditionFailed) {
		writeError(w, http.StatusConflict, "task file version changed")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "task file read unavailable")
		return
	}
	defer stream.Close()
	expectedSize := meta.Size - start
	if length >= 0 && expectedSize > length {
		expectedSize = length
	}
	if textView {
		data, err := io.ReadAll(io.LimitReader(stream, expectedSize+1))
		if err != nil || int64(len(data)) != expectedSize {
			writeError(w, 503, "task file read incomplete")
			return
		}
		if start+int64(len(data)) < meta.Size {
			if !utf8.Valid(data) {
				last := len(data) - 1
				for last >= 0 && !utf8.RuneStart(data[last]) {
					last--
				}
				if last >= 0 && !utf8.FullRune(data[last:]) {
					data = data[:last]
				}
			}
		}
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			writeError(w, http.StatusUnsupportedMediaType, "file is not UTF-8 text or offset splits a character; use get for binary files")
			return
		}
		next := start + int64(len(data))
		// Older artifacts have no stored flag. Check the preview bytes already read.
		sensitive := catalog.published[name].Sensitive || artifactSensitive(name, artifactMediaType(name), data)
		httputil.WriteJSON(w, http.StatusOK, struct {
			TaskID     string `json:"taskId"`
			Name       string `json:"name"`
			Version    string `json:"version"`
			Text       string `json:"text"`
			Truncated  bool   `json:"truncated"`
			NextOffset int64  `json:"nextOffset"`
			Sensitive  bool   `json:"sensitive,omitempty"`
		}{id, name, version, string(data), next < meta.Size, next, sensitive})
		return
	}
	data, err := taskblob.Capture(stream, expectedSize)
	if err != nil {
		writeError(w, 503, "task file read unavailable")
		return
	}
	defer data.Close()
	if data.Size != expectedSize {
		writeError(w, 503, "task file read incomplete")
		return
	}
	if artifact, exists := catalog.published[name]; exists && data.Digest != artifact.SHA256 {
		writeError(w, 503, "artifact content verification failed")
		return
	}
	if artifact, exists := catalog.published[name]; exists {
		w.Header().Set("X-AgentTeams-Artifact-ID", artifact.ArtifactID)
	}
	w.Header().Set("ETag", httputil.EtagQuoted(version))
	w.Header().Set("X-Content-SHA256", data.Digest)
	// Only validate a complete download after checking access, the requested
	// version and the captured bytes. A stale or corrupt artifact must never
	// authorize reuse of a cached copy.
	w.Header().Set("Cache-Control", httputil.ETagCacheControl)
	if httputil.IfNoneMatchMatches(strings.Join(r.Header.Values("If-None-Match"), ","), version) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(data.Size, 10))
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(name)}))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, data.Reader())
}

// A team match alone does not assign a Worker to the source material.
func (h *TaskHandler) mainInputAssignee(r *http.Request, raw json.RawMessage, caller *authpkg.CallerIdentity) bool {
	var nodes []map[string]json.RawMessage
	if json.Unmarshal(raw, &nodes) != nil {
		return false
	}
	for _, node := range nodes {
		var status, id string
		if json.Unmarshal(node["task_id"], &id) != nil || id == "" || node["task_cancellation"] != nil {
			continue
		}
		if v, ok := node["status"]; ok && (json.Unmarshal(v, &status) != nil || (status != "assigned" && status != "in_progress")) {
			continue
		}
		if taskAssignedTo(node, caller.Username, caller.WorkerName, caller.MatrixUserID) || h.recovery != nil && h.recovery.owns(r.Context(), caller, node) {
			return true
		}
	}
	return false
}
