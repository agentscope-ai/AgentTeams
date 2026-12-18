package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

func mayRetryTaskHandoff(caller *authpkg.CallerIdentity, event coordinationEvent) bool {
	return caller != nil && (caller.Role == authpkg.RoleAdmin ||
		caller.Role == authpkg.RoleManager && event.ActorRole == caller.Role && event.ActorName == caller.Username)
}

func matchesTaskHandoff(d coordinationDelivery, task taskResource, receiptID string) bool {
	return d.Event.ID == receiptID && d.Event.StorageTeam == task.Team && d.Event.Recipient == task.AssignedTo &&
		d.Event.Kind == "handoff" && d.Event.Protocol == "task/v1" && d.Transport == "matrix" &&
		slices.ContainsFunc(d.Event.Tasks, func(item mainTaskRequest) bool { return item.TaskID == task.ID })
}

func taskHandoffReceiptID(record map[string]any) string {
	id := coordinationString(record, "handoff_id")
	if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
		return ""
	}
	return id
}

func (h *ProjectHandler) taskHandoffDeliveryStatus(ctx context.Context, task taskResource, record map[string]any, r *http.Request) (taskNotificationStatus, bool) {
	id := taskHandoffReceiptID(record)
	if id == "" || task.Kind != "main" || task.Status != "planned" || record["task_plan"] != nil {
		return taskNotificationStatus{}, false
	}
	for _, prefix := range []string{coordinationPending, coordinationDone} {
		data, err := h.oss.GetObject(ctx, prefix+id+".json")
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		var d coordinationDelivery
		if err != nil || json.Unmarshal(data, &d) != nil || !matchesTaskHandoff(d, task, id) {
			break
		}
		notice := taskNotificationStatus{Status: d.Status, EventID: id, Recipient: d.Event.RecipientName}
		if d.Status == "failed" {
			notice.Error = d.Error
			if d.HandoffRetryable && mayRetryTaskHandoff(authpkg.CallerFromContext(r.Context()), d.Event) {
				notice.RetryNativeID = d.NativeID
			}
		}
		return notice, true
	}
	return taskNotificationStatus{}, false
}

func (h *ProjectHandler) RetryTaskHandoff(w http.ResponseWriter, r *http.Request) {
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil || caller.Role != authpkg.RoleAdmin && caller.Role != authpkg.RoleManager {
		writeError(w, http.StatusForbidden, "task handoff recovery requires an operator")
		return
	}
	id := r.PathValue("id")
	var input struct{ NativeID string }
	if !isSafeTaskID(id) || json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&input) != nil ||
		!strings.HasPrefix(input.NativeID, "matrix:$") {
		writeError(w, http.StatusBadRequest, "task id and failed native delivery id required")
		return
	}
	key, team, ok := h.resolveTaskMetaCommitKey(w, r, id)
	if !ok {
		return
	}
	strict, ok := h.oss.(conditionalWriter)
	if !ok || h.coordination == nil {
		writeError(w, http.StatusServiceUnavailable, "coordination storage unavailable")
		return
	}
	ctx := r.Context()
	for range 8 {
		data, err := h.oss.GetObject(ctx, key)
		var record map[string]any
		if err != nil || json.Unmarshal(data, &record) != nil {
			writeError(w, http.StatusServiceUnavailable, "task state unavailable")
			return
		}
		receiptID := taskHandoffReceiptID(record)
		if receiptID == "" || record["task_id"] != id || record["task_kind"] != "main" {
			break
		}
		receiptKey := coordinationPending + receiptID + ".json"
		data, err = h.oss.GetObject(ctx, receiptKey)
		archived := errors.Is(err, os.ErrNotExist)
		if archived {
			data, err = h.oss.GetObject(ctx, coordinationDone+receiptID+".json")
			if errors.Is(err, os.ErrNotExist) {
				break
			}
		}
		var d coordinationDelivery
		task := taskResource{ID: id, Team: team, AssignedTo: coordinationString(record, "assigned_to")}
		if err != nil || json.Unmarshal(data, &d) != nil {
			writeError(w, http.StatusServiceUnavailable, "coordination receipt unavailable")
			return
		}
		if !matchesTaskHandoff(d, task, receiptID) || !mayRetryTaskHandoff(caller, d.Event) {
			writeError(w, http.StatusForbidden, "task handoff is outside the caller's recovery scope")
			return
		}
		if slices.Contains(d.PreviousNativeIDs, input.NativeID) {
			httputil.WriteJSON(w, http.StatusAccepted, map[string]string{"status": d.Status, "eventId": receiptID})
			return
		}
		if archived || len(d.Event.Tasks) != 1 || d.Status != "failed" || !d.HandoffRetryable || d.NativeID != input.NativeID ||
			record["status"] != "planned" || record["task_plan"] != nil || record["task_cancellation"] != nil {
			break
		}
		d.queueNextNativeAttempt()
		next, _ := json.Marshal(d)
		if err := strict.PutObjectIfMatchStrict(ctx, receiptKey, next, contentETag(data)); err != nil {
			if errors.Is(err, oss.ErrPreconditionFailed) {
				continue
			}
			writeError(w, http.StatusServiceUnavailable, "handoff retry could not be saved")
			return
		}
		h.coordination.wakeRunner()
		httputil.WriteJSON(w, http.StatusAccepted, map[string]string{"status": d.Status, "eventId": receiptID})
		return
	}
	writeError(w, http.StatusConflict, "the task no longer has a retryable first handoff for that attempt")
}
