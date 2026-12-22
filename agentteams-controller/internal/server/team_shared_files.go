package server

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Personal and shared moves delete only the version actually copied.
func matchesFileDigest(r *http.Request, data []byte) bool {
	return r.Header.Get("X-File-SHA256") == fmt.Sprintf("%x", sha256.Sum256(data))
}

func (h *humanFilesHandler) mutateTeamFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if caller := authpkg.CallerFromContext(ctx); caller == nil || caller.Role != authpkg.RoleAdmin {
		httputil.WriteError(w, 403, "administrator required")
		return
	}
	var team v1beta1.Team
	if err := h.client.Get(ctx, client.ObjectKey{Name: r.PathValue("name"), Namespace: h.namespace}, &team); err != nil {
		httputil.WriteError(w, 404, "team not found")
		return
	}
	name := team.Spec.EffectiveTeamName(team.Name)
	rel, err := validateHumanFilePath(r.PathValue("path"))
	if err != nil || rel == "" || rel != r.PathValue("path") || name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		httputil.WriteError(w, 400, "invalid path")
		return
	}
	switch strings.Split(rel, "/")[0] {
	case "tasks", "projects":
		httputil.WriteError(w, 403, "managed directory")
		return
	}
	if h.oss == nil {
		writeStorageUnavailable(w)
		return
	}
	key := "teams/" + name + "/shared/" + rel
	lock, err := h.acquireHumanPathLock(ctx, "team-"+name, rel, h.pathLockTTL)
	if err != nil {
		httputil.WriteError(w, 409, "file busy")
		return
	}
	defer lock.Release(ctx)
	if r.Method == http.MethodPut {
		if r.Header.Get("If-None-Match") != "*" {
			httputil.WriteError(w, 428, "create only")
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.maxFileBytes))
		if err != nil {
			httputil.WriteError(w, 413, "cannot read file")
			return
		}
		if lock.Verify(ctx) != nil {
			httputil.WriteError(w, 409, "file busy")
			return
		}
		if err = h.oss.PutObjectIfAbsent(ctx, key, data); err != nil {
			if errors.Is(err, oss.ErrPreconditionFailed) {
				httputil.WriteError(w, 412, "already exists")
				return
			}
			writeStorageError(w, err, "write failed", "write failed")
			return
		}
	} else if r.Method == http.MethodDelete {
		meta, err := h.oss.StatMeta(ctx, key)
		if errors.Is(err, os.ErrNotExist) {
			w.WriteHeader(204)
			return
		}
		if err != nil || meta.Size > h.maxFileBytes {
			httputil.WriteError(w, 409, "cannot verify file")
			return
		}
		data, _, err := h.readFileSnapshot(ctx, key)
		if err != nil {
			writeHumanFileSnapshotError(w, err)
			return
		}
		if !matchesFileDigest(r, data) || lock.Verify(ctx) != nil {
			httputil.WriteError(w, 412, "file changed")
			return
		}
		if err = h.oss.DeleteObject(ctx, key); err != nil {
			writeStorageError(w, err, "delete failed", "delete failed")
			return
		}
	} else {
		w.WriteHeader(405)
		return
	}
	w.WriteHeader(204)
}
