package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

func (h *WorkerMatrixHandler) GetGroupRun(w http.ResponseWriter, r *http.Request) {
	name, ok := h.readName(w, r)
	if !ok {
		return
	}
	record, _, err := h.store.GroupRun(r.Context(), name, r.PathValue("run"))
	if err != nil {
		h.writeError(w, err)
		return
	}
	httputil.WriteJSON(w, 200, record)
}

func (h *WorkerMatrixHandler) UpdateGroupRun(w http.ResponseWriter, r *http.Request) {
	name, instance, runtime, _, ok := h.identity(w, r)
	if !ok {
		return
	}
	var request struct {
		InstanceID  string   `json:"instance_id"`
		ProcessID   string   `json:"process_id"`
		Action      string   `json:"action"`
		RoomID      string   `json:"room_id,omitempty"`
		Controllers []string `json:"controllers,omitempty"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, taskMetaCommitMaxBytes))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF || request.ProcessID == "" ||
		request.ProcessID != r.Header.Get("X-AgentTeams-Process-ID") ||
		(request.Action != "start" && request.Action != "end") ||
		(request.Action == "start" && (!strings.HasPrefix(request.RoomID, "!") || len(request.Controllers) == 0)) {
		writeError(w, 400, "valid group run and current process required")
		return
	}
	ctx := r.Context()
	state, _, err := h.store.Load(ctx, name)
	if err != nil {
		h.writeError(w, err)
		return
	}
	start := service.WorkerStart{InstanceID: instance, Runtime: runtime, ProcessID: request.ProcessID}
	if request.InstanceID != instance || state.ActiveStart != start {
		writeError(w, 409, "group run belongs to a different Worker start")
		return
	}
	record, err := h.store.SaveGroupRun(ctx, name, r.PathValue("run"), service.WorkerMatrixGroupRun{
		RoomID: request.RoomID, Controllers: request.Controllers, Owner: start,
	}, request.Action == "end")
	if err != nil {
		h.writeError(w, err)
		return
	}
	httputil.WriteJSON(w, 200, record)
}

// UpdateGroupControl records the outcome on the retained input. A request
// already claimed by a native process never grants a second application.
func (h *WorkerMatrixHandler) UpdateGroupControl(w http.ResponseWriter, r *http.Request) {
	name, instance, runtime, account, ok := h.identity(w, r)
	if !ok {
		return
	}
	var request struct {
		InstanceID string `json:"instance_id"`
		ProcessID  string `json:"process_id"`
		Action     string `json:"action"`
		Status     string `json:"status,omitempty"`
		Reason     string `json:"reason,omitempty"`
		TaskID     string `json:"task_id,omitempty"`
		TeamID     string `json:"team_id,omitempty"`
		RunID      string `json:"run_id,omitempty"`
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
	if input.PromotedFor != "" && (request.Action == "queue_ended" || request.Action == "claim") {
		httputil.WriteJSON(w, 200, map[string]any{"apply": false, "status": "queued"})
		return
	}
	direct := input.DirectExecutionControl()
	if input.Intent != "control" || (input.Input.Type != service.GroupControlEvent &&
		(direct == nil || request.Action != "queue_ended")) {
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
	queued := false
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
		// The registered replacement may settle a claim. A repeated claim
		// still cannot apply the native action twice.
		if !valid ||
			(control.Status != "started" && (control.Status != request.Status || control.Reason != request.Reason)) {
			writeError(w, 409, "group control result does not match its claim")
			return
		}
		if control.Status == "started" && request.Status == "accepted" && request.TeamID != "" && isSafeTaskID(request.TaskID) {
			control.TaskID, control.TeamID = request.TaskID, request.TeamID
		}
		control.Status, control.Reason = request.Status, request.Reason
	case "queue_ended", "reject_ended":
		record, _, err := h.store.GroupRun(ctx, name, request.RunID)
		if err != nil {
			h.writeError(w, err)
			return
		}
		action, _ := input.Input.Content["action"].(string)
		targets, _ := input.Input.Content["targets"].([]any)
		targeted := slices.ContainsFunc(targets, func(value any) bool {
			target, ok := value.(map[string]any)
			return ok && account != "" && target["agent_id"] == account && target["run_id"] == request.RunID
		})
		if direct != nil {
			action, _ = direct["action"].(string)
			targeted = account != "" && direct["agent_id"] == account && direct["run_id"] == request.RunID
		}
		if !targeted || (request.Action == "queue_ended" && action != "steer") ||
			(request.Action == "reject_ended" && action != "stop") ||
			input.RoomID != record.RoomID || !slices.Contains(record.Controllers, input.Input.Sender) ||
			(!record.Ended && record.Owner == start) {
			writeError(w, 409, "control does not match an ended group run")
			return
		}
		// A claimed action can be queued only when the native adapter
		// confirmed that the turn had already closed without applying it.
		if request.Action == "queue_ended" && input.NativeCommit == nil &&
			(control.Status == "" || (control.Status == "rejected" && !control.Acked &&
				control.Reason == "run_ending")) {
			input.PromotedFor, input.Intent = account, "message"
			input.Work = &service.WorkerMatrixWork{Kind: "message"}
			input.Execution = nil
			queued = true
		} else if request.Action == "reject_ended" && control.Status == "" && input.NativeCommit == nil {
			control.Owner, control.Status, control.Reason = start, "rejected", "run_ended"
		}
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
	// Only project a committed acceptance. If finish was interrupted after
	// its conditional write, backfill the projection before retiring on ack.
	saveAccepted := func() bool {
		if control.Status == "accepted" && control.TaskID != "" && !before.Acked {
			if err := saveTaskSupplement(ctx, h.deps.OSS, name, control.TeamID, control.TaskID, *input); err != nil {
				writeError(w, 503, "task supplement unavailable")
				return false
			}
		}
		return true
	}
	if request.Action == "ack" && !saveAccepted() {
		return
	}
	if control != before {
		input.Execution, _ = json.Marshal(control)
	}
	if queued || control != before {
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
	if request.Action == "finish" && !saveAccepted() {
		return
	}
	if queued {
		httputil.WriteJSON(w, 200, map[string]any{"apply": false, "status": "queued"})
		return
	}
	if apply && !handoffClaimStillOpen(w, r, h.deps.OSS, name, start) {
		return
	}
	if control.Acked {
		h.probes.Remove(name + "/" + key)
		_ = h.store.Retire(ctx, name, start, key)
	}
	httputil.WriteJSON(w, 200, map[string]any{"apply": apply, "status": control.Status, "reason": control.Reason, "acked": control.Acked})
}
