package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

// UpdateGroupControl records the outcome on the retained input. A request
// already claimed by a native process never grants a second application.
func (h *WorkerMatrixHandler) UpdateGroupControl(w http.ResponseWriter, r *http.Request) {
	name, instance, runtime, _, ok := h.identity(w, r)
	if !ok {
		return
	}
	var request struct {
		InstanceID string `json:"instance_id"`
		ProcessID  string `json:"process_id"`
		Action     string `json:"action"`
		Status     string `json:"status,omitempty"`
		Reason     string `json:"reason,omitempty"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, taskMetaCommitMaxBytes))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF || request.ProcessID == "" ||
		len(request.ProcessID) > 256 || request.ProcessID != r.Header.Get("X-AgentTeams-Process-ID") || len(request.Reason) > 128 {
		writeError(w, 400, "valid group control and current process required")
		return
	}
	ctx := r.Context()
	start := service.WorkerStart{InstanceID: instance, Runtime: runtime, ProcessID: request.ProcessID}
	state, _, err := h.store.Load(ctx, name)
	if err != nil {
		h.writeError(w, err)
		return
	}
	if request.InstanceID != instance || state.ActiveStart != start {
		writeError(w, 409, "group control belongs to a different Worker start")
		return
	}
	key := r.PathValue("key")
	input, etag, err := h.store.InputSnapshot(ctx, name, key)
	if err != nil {
		h.writeError(w, err)
		return
	}
	if input.Intent != "control" || input.Input.Type != service.GroupControlEvent {
		writeError(w, 409, "group control input required")
		return
	}
	var control service.WorkerMatrixGroupControl
	if len(input.Execution) != 0 && json.Unmarshal(input.Execution, &control) != nil {
		writeError(w, 503, "group control state unavailable")
		return
	}
	before := control
	apply := false
	switch request.Action {
	case "claim":
		if control.Status == "" {
			op, err := executionHandoff(ctx, h.deps.OSS, name, start)
			if err != nil {
				writeHandoffAdmissionError(w, err)
				return
			}
			if err := checkHandoffExecution(op, start, "claim"); err != nil {
				writeError(w, 409, err.Error())
				return
			}
			control.Owner, control.Status, apply = start, "started", true
		}
	case "finish":
		action, _ := input.Input.Content["action"].(string)
		valid := request.Status == "rejected" || request.Status == "accepted" && action == "steer" ||
			request.Status == "stopped" && action == "stop"
		if control.Owner != start || !valid ||
			(control.Status != "started" && (control.Status != request.Status || control.Reason != request.Reason)) {
			writeError(w, 409, "group control result does not match its claim")
			return
		}
		control.Status, control.Reason = request.Status, request.Reason
	case "ack":
		if control.Status == "" || control.Status == "started" {
			writeError(w, 409, "group control has no confirmed result")
			return
		}
		control.Acked = true
	default:
		writeError(w, 400, "unknown group control action")
		return
	}
	if control != before {
		input.Execution, _ = json.Marshal(control)
		body, err := json.Marshal(input)
		strict, ok := h.deps.OSS.(conditionalWriter)
		if err != nil || !ok {
			writeError(w, 503, "group control storage unavailable")
			return
		}
		if err := strict.PutObjectIfMatchStrict(ctx, input.MemberPrefix+"/runtime/matrix/events/"+key+".json", body, etag); err != nil {
			if errors.Is(err, oss.ErrPreconditionFailed) {
				writeError(w, 409, "group control changed")
			} else {
				writeError(w, 503, "group control commit failed")
			}
			return
		}
	}
	if apply && !handoffClaimStillOpen(w, r, h.deps.OSS, name, start) {
		return
	}
	if control.Acked {
		_ = h.store.Retire(ctx, name, start, key)
	}
	httputil.WriteJSON(w, 200, map[string]any{"apply": apply, "status": control.Status, "reason": control.Reason, "acked": control.Acked})
}
