package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

type taskRoomBinding struct {
	TaskID             string `json:"taskId"`
	TeamID             string `json:"teamId"`
	ExecutionTaskID    string `json:"executionTaskId,omitempty"`
	ambiguousExecution bool
	pendingTools       []*taskOperation
}

// roomTaskBinding resolves only the caller's own team; chat content cannot select a Task.
func (h *TaskRecoveryHandler) roomTaskBinding(ctx context.Context, room string) (*taskRoomBinding, error) {
	caller := authpkg.CallerFromContext(ctx)
	if caller == nil || caller.Team == "" || (caller.Role != authpkg.RoleWorker && caller.Role != authpkg.RoleTeamLeader) {
		return nil, nil
	}
	prefixes, aliases, err := h.project.taskMetaPrefixes(ctx)
	if err != nil {
		return nil, err
	}
	var binding *taskRoomBinding
	running := map[string]struct{}{}
	assigned := map[string]struct{}{}
	var pendingTools []*taskOperation
	for _, prefix := range prefixes {
		team := candidateTeam(prefix)
		if !callerMatchesStorageTeam(caller, team, aliases) {
			continue
		}
		children, err := h.project.oss.ListObjects(ctx, prefix)
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			key, ok := metaKeyFromListResult(prefix, child)
			if !ok {
				continue
			}
			body, err := h.project.oss.GetObject(ctx, key)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			var task map[string]json.RawMessage
			if err = json.Unmarshal(body, &task); err != nil {
				return nil, err
			}
			var roomID, id, kind, status string
			_ = json.Unmarshal(task["room_id"], &roomID)
			if roomID != room {
				continue
			}
			_ = json.Unmarshal(task["task_id"], &id)
			_ = json.Unmarshal(task["task_kind"], &kind)
			_ = json.Unmarshal(task["status"], &status)
			if id != path.Base(path.Dir(key)) {
				return nil, service.ErrWorkerStateInvalid
			}
			if kind == "main" {
				if binding != nil && binding.TaskID != id {
					return nil, service.ErrWorkerStateConflict
				}
				binding = &taskRoomBinding{TaskID: id, TeamID: team}
			} else if (status == "assigned" || status == "in_progress") && taskAssignedTo(task, caller.Username, caller.WorkerName, caller.MatrixUserID) {
				retired, err := h.project.taskExecutionSuperseded(ctx, key, task)
				if err != nil {
					return nil, err
				}
				if retired {
					continue
				}
				if status == "in_progress" {
					running[id] = struct{}{}
				} else {
					assigned[id] = struct{}{}
				}
				var owned taskExecution
				if json.Unmarshal(task["execution"], &owned) == nil && unresolvedOperation(owned.Checkpoint) {
					pendingTools = append(pendingTools, owned.Checkpoint.Operation)
				}
			}
		}
	}
	if binding != nil {
		// The room still has one main Task when a Worker has queued DAG
		// assignments. Continuations prefer its running execution.
		candidates := running
		if len(candidates) == 0 {
			candidates = assigned
		}
		if len(candidates) == 1 {
			for id := range candidates {
				binding.ExecutionTaskID = id
			}
		}
		binding.ambiguousExecution = len(candidates) > 1
		binding.pendingTools = pendingTools
	}
	return binding, nil
}

func (h *TaskRecoveryHandler) GetRoomContext(w http.ResponseWriter, r *http.Request) {
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil || (caller.ServiceAccountNamespace != "" && caller.ServiceAccountNamespace != h.deps.Namespace) {
		writeError(w, 403, "Task room context is outside your namespace")
		return
	}
	room := r.URL.Query().Get("roomId")
	if !strings.HasPrefix(room, "!") || len(room) > 1024 {
		writeError(w, 400, "valid roomId required")
		return
	}
	binding, err := h.roomTaskBinding(r.Context(), room)
	if errors.Is(err, service.ErrWorkerStateConflict) {
		writeError(w, 409, "room Task binding is ambiguous")
		return
	}
	if err != nil {
		writeError(w, 503, "Task room context unavailable")
		return
	}
	if binding == nil {
		httputil.WriteJSON(w, 200, struct{}{})
		return
	}
	httputil.WriteJSON(w, 200, binding)
}
