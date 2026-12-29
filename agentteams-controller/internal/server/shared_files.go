package server

import (
	"io"
	"net/http"
	"slices"
	"strings"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/google/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func sharedPathOK(rel string) bool {
	if rel == "" {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		switch part {
		case "", ".", "..", ".ssh", ".hermes", ".qwenpaw.secret", ".copaw.secret", "credentials", "credentials.yaml", "credentials.yml", "worker.token", "service-account.token", "openclaw.json":
			return false
		}
		if strings.HasSuffix(part, ".lock") || strings.ContainsRune(part, '\\') || strings.IndexFunc(part, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
			return false
		}
	}
	return true
}

// Team reads follow the visible team scope. Saving a copy additionally requires
// explicit membership, including for administrators, and never replaces a key.
func (h *humanFilesHandler) sharedFiles(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	id := q.Get("team")
	actor := auth.CallerFromContext(ctx)
	if actor == nil || actor.MatrixUserID == "" || actor.Username == "" || (actor.Role != auth.RoleAdmin && (actor.Role != auth.RoleHuman || !actor.TeamMatches(id))) {
		httputil.WriteError(w, 403, "team access denied")
		return
	}
	var team v1.Team
	if id == "" || h.client.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: id}, &team) != nil {
		httputil.WriteError(w, 404, "team not found")
		return
	}
	name := team.Spec.EffectiveTeamName(team.Name)
	dir := strings.TrimSuffix(q.Get("prefix"), "/")
	key := q.Get("key")
	if !sharedPathOK(name) || strings.Contains(name, "/") || (q.Get("prefix") != "" && !sharedPathOK(dir)) || (q.Has("key") && (!sharedPathOK(key) || q.Has("prefix") || r.Method == "POST")) {
		httputil.WriteError(w, 400, "invalid shared path")
		return
	}
	if h.oss == nil {
		writeStorageUnavailable(w)
		return
	}
	root := "teams/" + name + "/shared/"
	w.Header().Set("Cache-Control", "private, no-store")
	if r.Method == "POST" {
		member := team.Spec.Admin != nil && team.Spec.Admin.Name == actor.Username || slices.ContainsFunc(team.Spec.HumanMembers, func(m v1.TeamMemberSpec) bool { return m.Name == actor.Username })
		if !member || (dir != "聊天附件" && dir != "任务文件") {
			httputil.WriteError(w, 403, "copy destination denied")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, h.maxFileBytes+(64<<10))
		reader, err := r.MultipartReader()
		if err != nil {
			httputil.WriteError(w, 400, "multipart required")
			return
		}
		part, err := reader.NextPart()
		if err != nil || part.FormName() != "file" || !sharedPathOK(part.FileName()) {
			httputil.WriteError(w, 400, "invalid file")
			return
		}
		data, err := io.ReadAll(io.LimitReader(part, h.maxFileBytes+1))
		if err != nil || int64(len(data)) > h.maxFileBytes {
			httputil.WriteError(w, 413, "invalid file size")
			return
		}
		key = dir + "/" + uuid.NewString() + "-" + part.FileName()
		if err = h.oss.PutObjectIfAbsent(ctx, root+key, data); err != nil {
			writeStorageError(w, err, "copy failed", "copy failed")
			return
		}
		httputil.WriteJSON(w, 200, map[string]string{"key": key})
		return
	}
	if key != "" {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if storage, ok := h.oss.(oss.RangeReader); ok {
			stream, err := storage.OpenRange(ctx, root+key, 0, -1, "")
			if err != nil {
				writeHumanFileSnapshotError(w, err)
				return
			}
			defer stream.Close()
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", "attachment")
			if _, err := io.Copy(w, stream); err != nil {
				panic(http.ErrAbortHandler)
			}
			return
		}
		data, err := h.oss.GetObject(ctx, root+key)
		if err != nil {
			writeHumanFileSnapshotError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment")
		_, _ = w.Write(data)
		return
	}
	if dir != "" {
		dir += "/"
	}
	infos, err := h.oss.ListObjectsDetailed(ctx, root+dir)
	if err != nil {
		writeStorageError(w, err, "list failed", "list failed")
		return
	}
	type row struct {
		Key    string `json:"key"`
		Size   int64  `json:"size"`
		Prefix bool   `json:"isPrefix"`
	}
	rows := []row{}
	seen := map[string]bool{}
	for _, info := range infos {
		tail := info.Name
		if !sharedPathOK(strings.TrimSuffix(tail, "/")) {
			continue
		}
		child, _, folder := strings.Cut(tail, "/")
		size := info.Size
		if folder {
			child += "/"
			size = 0
		}
		if !seen[child] {
			rows = append(rows, row{dir + child, size, folder})
			seen[child] = true
		}
	}
	httputil.WriteJSON(w, 200, map[string]any{"root": root, "objects": rows})
}
