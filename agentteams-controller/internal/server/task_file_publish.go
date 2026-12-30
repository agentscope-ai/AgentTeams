package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskblob"
)

type publishedTaskFile struct {
	ArtifactID string `json:"artifactId"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Version    string `json:"version"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	Sensitive  bool   `json:"sensitive,omitempty"`
}

// The current file backend keeps this index in the Task's conditional record.
// Object keys are derived server-side and never appear in the public resource.
type taskFileIndex struct {
	Artifacts map[string]publishedTaskFile `json:"artifacts"`
	Heads     map[string]string            `json:"heads"`
	Receipts  map[string]string            `json:"publication_receipts,omitempty"`
}

func validTaskFileName(name string) bool {
	return name != "" && name != "." && name != ".." && path.Clean(name) == name &&
		!strings.HasPrefix(name, "/") && !strings.HasPrefix(name, "../") && !strings.ContainsAny(name, "\\\x00")
}

func validArtifactDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size && value == strings.ToLower(value)
}

func validPublicationKey(key string) bool {
	if len(key) == 0 || len(key) > 128 {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func (h *TaskHandler) PublishTaskFile(w http.ResponseWriter, r *http.Request) {
	id, name := r.PathValue("id"), r.URL.Query().Get("name")
	kind := r.URL.Query().Get("kind")
	if kind == "" {
		kind = "intermediate"
	}
	if !isSafeTaskID(id) || !validTaskFileName(name) || (kind != "intermediate" && kind != "output") {
		writeError(w, 400, "invalid task file identity or kind")
		return
	}
	var receiptKey string
	if keys := r.Header.Values("Idempotency-Key"); len(keys) != 0 {
		if len(keys) != 1 || !validPublicationKey(keys[0]) {
			writeError(w, 400, "invalid publication idempotency key")
			return
		}
		sum := sha256.Sum256([]byte(keys[0]))
		receiptKey = hex.EncodeToString(sum[:])
	}
	caller := authpkg.CallerFromContext(r.Context())
	if !recoveryCaller(caller) {
		writeError(w, 403, "assigned execution identity required")
		return
	}
	key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
	if !ok {
		return
	}
	policy, err := filePolicy(r.Context(), h.oss)
	if err != nil {
		writeError(w, 503, err.Error())
		return
	}
	var data *taskblob.Snapshot
	for attempt := 0; attempt < 3; attempt++ {
		current, err := h.oss.GetObject(r.Context(), key)
		var task map[string]json.RawMessage
		if err != nil || json.Unmarshal(current, &task) != nil {
			writeError(w, 503, "task snapshot unavailable")
			return
		}
		var status, taskID string
		_ = json.Unmarshal(task["status"], &status)
		_ = json.Unmarshal(task["task_id"], &taskID)
		if taskID != id || (status != "in_progress" && status != "submitted") {
			writeError(w, 409, "task is not executing")
			return
		}
		execution, ok := h.ownedTaskExecution(w, r, task, kind == "output")
		if !ok {
			return
		}
		if superseded, err := h.taskExecutionSuperseded(r.Context(), key, task); err != nil {
			writeError(w, 503, "main task plan unavailable")
			return
		} else if superseded {
			writeError(w, 409, "task execution was superseded by rework")
			return
		}
		if data == nil {
			if r.ContentLength > policy.MaxBytes {
				writeError(w, 413, fmt.Sprintf("task file exceeds %d bytes", policy.MaxBytes))
				return
			}
			data, err = taskblob.Capture(r.Body, policy.MaxBytes)
			if errors.Is(err, taskblob.ErrTooLarge) {
				writeError(w, 413, fmt.Sprintf("task file exceeds %d bytes", policy.MaxBytes))
				return
			}
			if err != nil {
				writeError(w, 503, "task upload incomplete or temporary storage unavailable")
				return
			}
			defer data.Close()
		}
		digest := data.Digest
		identity, _ := json.Marshal([]string{team, id, name, kind, digest})
		identityHash := sha256.Sum256(identity)
		artifact := publishedTaskFile{ArtifactID: hex.EncodeToString(identityHash[:]), Name: name, Kind: kind, Version: digest, SHA256: digest, Size: data.Size}
		index := taskFileIndex{Artifacts: map[string]publishedTaskFile{}, Heads: map[string]string{}}
		if raw := task["task_files"]; len(raw) > 0 && json.Unmarshal(raw, &index) != nil {
			writeError(w, 503, "invalid task file index")
			return
		}
		if index.Artifacts == nil || index.Heads == nil {
			writeError(w, 503, "invalid task file index")
			return
		}
		previous, exists := index.Artifacts[artifact.ArtifactID]
		// A warning is metadata, not part of the immutable file identity.
		artifact.Sensitive = previous.Sensitive
		if exists && previous != artifact {
			writeError(w, 409, "artifact identity conflict")
			return
		}
		if receiptKey != "" {
			// Bind the operation to the authenticated execution and immutable file identity.
			// Receipt and head are committed in the same Task CAS below.
			input, _ := json.Marshal([]any{caller.Role, caller.Username, execution.Generation, execution.ProcessID, execution.InstanceID, artifact.ArtifactID})
			hash := sha256.Sum256(input)
			fingerprint := hex.EncodeToString(hash[:])
			if recorded, ok := index.Receipts[receiptKey]; ok {
				if recorded != fingerprint {
					writeError(w, 409, "publication key already used for different inputs")
					return
				}
				if !exists {
					writeError(w, 503, "publication receipt has no artifact")
					return
				}
				httputil.WriteJSON(w, 200, previous)
				return
			}
			if index.Receipts == nil {
				index.Receipts = make(map[string]string)
			}
			index.Receipts[receiptKey] = fingerprint
		} else if exists {
			// Preserve content-only retries from older clients; they cannot promote old content.
			httputil.WriteJSON(w, 200, previous)
			return
		}

		// A CLI submit retry may repeat uploads after its first candidate was
		// committed. Return the exact registered content without changing heads.
		if status == "submitted" {
			if !exists {
				writeError(w, 409, "submitted task files are immutable")
				return
			}
			httputil.WriteJSON(w, 200, previous)
			return
		}

		commit, commitOK := h.oss.(conditionalWriter)
		if !commitOK {
			writeError(w, 503, "conditional artifact storage required")
			return
		}
		if !exists {
			artifact.Sensitive = artifactSensitive(name, artifactMediaType(name), data.Sample)
			if err := h.storeTaskBlob(r.Context(), path.Dir(key)+"/artifacts/"+digest, data); err != nil {
				writeError(w, 503, err.Error())
				return
			}
		}
		index.Artifacts[artifact.ArtifactID], index.Heads[name] = artifact, artifact.ArtifactID
		task["task_files"], _ = json.Marshal(index)
		next, err := json.Marshal(task)
		if err != nil || len(next) > taskMetaCommitMaxBytes {
			writeError(w, 413, "task file index exceeds task record limit")
			return
		}
		if err := commit.PutObjectIfMatchStrict(r.Context(), key, next, contentETag(current)); err != nil {
			if errors.Is(err, oss.ErrPreconditionFailed) {
				continue
			}
			writeError(w, 503, "artifact registration unavailable; retry the same upload")
			return
		}
		httputil.WriteJSON(w, 200, artifact)
		return
	}
	writeError(w, 409, "task state changed during artifact publication; retry the same upload")
}

func validateTaskFileIndexCommit(w http.ResponseWriter, current, next []byte) bool {
	before, had := rawJSONField(current, "task_files")
	after, has := rawJSONField(next, "task_files")
	if had != has || (had && !sameJSONValue(before, after)) {
		writeError(w, http.StatusForbidden, "task file index is server-owned; use the task file API")
		return false
	}
	return true
}

func (h *TaskHandler) verifyTaskFileContent(ctx context.Context, key string, file publishedTaskFile) error {
	if !validTaskFileName(file.Name) || !validArtifactDigest(file.SHA256) || file.Version != file.SHA256 {
		return errors.New("invalid artifact reference")
	}
	return verifyBlob(ctx, h.oss, path.Dir(key)+"/artifacts/"+file.SHA256, file.Size, file.SHA256)
}

func verifyBlob(ctx context.Context, store oss.StorageClient, key string, size int64, digest string) error {
	if size < 0 || size > taskblob.MaxSinglePut {
		return taskblob.ErrTooLarge
	}
	if size > taskblob.SampleBytes {
		if reader, ok := store.(oss.RangeReader); ok {
			stream, err := reader.OpenRange(ctx, key, 0, -1, "")
			if err != nil {
				return err
			}
			defer stream.Close()
			h := sha256.New()
			n, err := io.Copy(h, io.LimitReader(stream, size+1))
			if err != nil || n != size || hex.EncodeToString(h.Sum(nil)) != digest {
				return errors.New("artifact content unavailable or changed")
			}
			return nil
		}
		if size > taskblob.LegacyMaxBytes {
			return errors.New("streaming artifact storage required")
		}
	}
	data, err := store.GetObject(ctx, key)
	sum := sha256.Sum256(data)
	if err != nil || int64(len(data)) != size || hex.EncodeToString(sum[:]) != digest {
		return errors.New("artifact content unavailable or changed")
	}
	return nil
}

func (h *TaskHandler) storeTaskBlob(ctx context.Context, blob string, data *taskblob.Snapshot) error {
	var err error
	create, createOK := h.oss.(createIfAbsentWriter)
	if !createOK {
		return errors.New("conditional artifact storage required")
	}

	if data.Size <= taskblob.SampleBytes {
		err = create.PutObjectIfNoneMatchStrict(ctx, blob, data.Sample)
	} else if writer, ok := h.oss.(interface {
		PutStreamIfNoneMatchStrict(context.Context, string, io.Reader, int64) error
	}); ok {
		err = writer.PutStreamIfNoneMatchStrict(ctx, blob, data.Reader(), data.Size)
	} else if data.Size <= taskblob.LegacyMaxBytes {
		// Preserve support for legacy storage adapters within the former limit.
		var buf []byte
		buf, err = io.ReadAll(data.Reader())
		if err == nil && int64(len(buf)) == data.Size {
			err = create.PutObjectIfNoneMatchStrict(ctx, blob, buf)
		} else {
			err = io.ErrUnexpectedEOF
		}
	} else {
		return errors.New("streaming artifact storage required")
	}
	if err != nil {
		if !errors.Is(err, oss.ErrPreconditionFailed) {
			return errors.New("artifact upload unavailable")
		}
		if verifyBlob(ctx, h.oss, blob, data.Size, data.Digest) != nil {
			return errors.New("artifact content verification failed")
		}
	}
	return nil
}
