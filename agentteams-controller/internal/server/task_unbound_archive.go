package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// A task cancelled before dispatch has no Matrix lifecycle. Never substitute
// its source conversation, which may be shared by other tasks.
func (h *ProjectHandler) unboundTaskAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !isSafeTaskID(id) {
			writeError(w, 400, "invalid task id")
			return
		}
		key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
		if !ok {
			return
		}
		teams, err := h.archives.teams(r.Context())
		if err != nil {
			writeError(w, 503, "team lookup unavailable")
			return
		}
		caller := authpkg.CallerFromContext(r.Context())
		_, archive, remove := taskRoomRights(caller, map[string]any{"roomKind": "task_room", "teamName": team}, teams)
		if !archive || (action == "delete" && !remove) {
			writeError(w, 403, "task archive permission required")
			return
		}
		store, ok := h.oss.(conditionalWriter)
		if !ok {
			writeError(w, 503, "conditional task storage unavailable")
			return
		}
		for attempt := 0; attempt < 3; attempt++ {
			// The storage ETag can be multipart. Pin the version before
			// reading, so a concurrent write invalidates our conditional put.
			meta, err := h.oss.StatMeta(r.Context(), key)
			if err != nil || meta.ETag == "" {
				writeError(w, 503, "task version unavailable")
				return
			}
			body, err := h.oss.GetObject(r.Context(), key)
			var task map[string]any
			if err != nil || json.Unmarshal(body, &task) != nil {
				writeError(w, 503, "task unavailable")
				return
			}
			nodes, valid := task["tasks"].([]any)
			if task["task_id"] != id || task["task_kind"] != "main" || coordinationString(task, "room_id") != "" || (task["status"] != "cancelled" && task["status"] != "completed" && task["status"] != "failed") || (task["tasks"] != nil && !valid) || len(nodes) > 0 || task["task_plan"] != nil {
				writeError(w, 409, "only closed tasks without a collaboration room or execution plan are eligible")
				return
			}
			archived := task["task_archived"] == true
			if action == "delete" && !archived {
				writeError(w, 409, "archive this task before deletion")
				return
			}
			if task["task_deleting"] == true && action != "delete" {
				writeError(w, 409, "finish deletion before changing archive state")
				return
			}
			if action == "delete" || archived != (action == "archive") {
				if action == "delete" {
					task["task_deleting"] = true
				} else {
					task["task_archived"] = action == "archive"
				}
				next, err := json.Marshal(task)
				if err != nil {
					writeError(w, 503, "task serialization failed")
					return
				}
				err = store.PutObjectIfMatchStrict(r.Context(), key, next, meta.ETag)
				if errors.Is(err, oss.ErrPreconditionFailed) {
					continue
				}
				if err != nil {
					writeError(w, 503, "task update failed")
					return
				}
			}
			if action == "delete" {
				if err := clearTaskRoomDirectories(r.Context(), h.oss, []string{strings.TrimSuffix(key, "meta.json")}); err != nil {
					writeError(w, 503, "task cleanup incomplete; retry deletion")
					return
				}
			}
			httputil.WriteJSON(w, 200, map[string]any{"id": id, "archived": action == "archive", "deleted": action == "delete"})
			return
		}
		writeError(w, 409, "task changed; refresh and retry")
	}
}
