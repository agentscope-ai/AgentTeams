package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

func rawField(body map[string]json.RawMessage, key string) (json.RawMessage, bool) {
	raw, ok := body[key]
	if !ok || jsonNull(raw) {
		return nil, false
	}
	return raw, true
}

func decodeStringPtr(raw json.RawMessage, field string) (*string, error) {
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("invalid %s", field)
	}
	return &v, nil
}

func (h *Handler) updateWorkerAdmin(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "worker.update", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return
	}
	if !caller.CanManageEnv() {
		h.fail(w, r, caller, "worker.update", http.StatusForbidden, httputil.CodeForbidden, "authorization denied: only admin/manager can use the native worker update")
		return
	}
	name := r.PathValue("name")
	if err := ValidateName(name); err != nil {
		h.writeValidationError(w, r, caller, "worker.update", err)
		return
	}
	var body map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)).Decode(&body); err != nil {
		h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON: "+err.Error())
		return
	}
	worker, err := h.Store.Get(r.Context(), name)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "worker.update", http.StatusNotFound, httputil.CodeNotFound, "update worker: not found")
		return
	}
	if err != nil {
		h.logger().Error("read worker for update failed", "worker", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "worker.update", http.StatusInternalServerError, httputil.CodeInternal, "update worker: internal error")
		return
	}
	next := worker.Spec()
	patch := map[string]json.RawMessage{}

	if raw, ok := rawField(body, "env"); ok {
		var env map[string]string
		if err := json.Unmarshal(raw, &env); err != nil {
			h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid env")
			return
		}
		if err := ValidateEnv(env, true); err != nil {
			h.writeValidationError(w, r, caller, "worker.update", err)
			return
		}
		patch["env"] = raw
		next.Env = env
	}
	if raw, ok := rawField(body, "approvalMode"); ok {
		v, err := decodeStringPtr(raw, "approvalMode")
		if err != nil || (*v != "" && *v != "ask" && *v != "allow") {
			h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "approvalMode must be ask or allow")
			return
		}
		patch["approvalMode"] = raw
		next.ApprovalMode = *v
	}
	if raw, ok := rawField(body, "mcpServers"); ok {
		if err := validateManagerMCPRaw(raw); err != nil {
			h.writeValidationError(w, r, caller, "worker.update", err)
			return
		}
		patch["mcpServers"] = raw
		next.MCPServers = raw
	}
	var autonomous, heartbeat *bool
	if raw, ok := rawField(body, "autonomousChecksEnabled"); ok {
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid autonomousChecksEnabled")
			return
		}
		autonomous = &v
	}
	if raw, ok := rawField(body, "llmHeartbeatEnabled"); ok {
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid llmHeartbeatEnabled")
			return
		}
		heartbeat = &v
	}
	if autonomous != nil && heartbeat != nil && *autonomous != *heartbeat {
		h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "autonomousChecksEnabled and llmHeartbeatEnabled disagree")
		return
	}
	if autonomous != nil {
		heartbeat = autonomous
	}
	if heartbeat != nil {
		patch["llmHeartbeatEnabled"] = json.RawMessage(fmt.Sprintf("%t", *heartbeat))
		v := *heartbeat
		next.LlmHeartbeatEnabled = &v
	}
	if raw, ok := rawField(body, "idleTimeout"); ok {
		v, err := decodeStringPtr(raw, "idleTimeout")
		if err != nil {
			h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
			return
		}
		patch["idleTimeout"] = raw
		next.IdleTimeout = *v
	}
	for _, field := range []string{"subagentModel", "llmStreamFirstContentTimeout", "llmStreamIdleTimeout", "llmMaxRetries", "llmBackoffBase", "llmBackoffCap", "llmMaxConcurrent", "llmMaxQpm", "llmRateLimitPause", "llmRateLimitJitter", "llmAcquireTimeout"} {
		if raw, ok := rawField(body, field); ok {
			v, err := decodeStringPtr(raw, field)
			if err != nil {
				h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
				return
			}
			patch[field] = raw
			switch field {
			case "subagentModel":
				next.SubagentModel = *v
			case "llmStreamFirstContentTimeout":
				next.LLMStreamFirstContentTimeout = *v
			case "llmStreamIdleTimeout":
				next.LLMStreamIdleTimeout = *v
			case "llmMaxRetries":
				next.LLMMaxRetries = *v
			case "llmBackoffBase":
				next.LLMBackoffBase = *v
			case "llmBackoffCap":
				next.LLMBackoffCap = *v
			case "llmMaxConcurrent":
				next.LLMMaxConcurrent = *v
			case "llmMaxQpm":
				next.LLMMaxQPM = *v
			case "llmRateLimitPause":
				next.LLMRateLimitPause = *v
			case "llmRateLimitJitter":
				next.LLMRateLimitJitter = *v
			case "llmAcquireTimeout":
				next.LLMAcquireTimeout = *v
			}
		}
	}
	if raw, ok := rawField(body, "modelProvider"); ok {
		v, err := decodeStringPtr(raw, "modelProvider")
		if err != nil {
			h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
			return
		}
		patch["modelProvider"] = raw
		next.ModelProvider = *v
	}
	for _, field := range []string{"model", "workerName", "runtime", "image", "identity", "soul", "agents", "package"} {
		if raw, ok := rawField(body, field); ok {
			var v string
			if err := json.Unmarshal(raw, &v); err != nil {
				h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid "+field)
				return
			}
			if v == "" {
				continue
			}
			switch field {
			case "model":
				next.Model = v
			case "workerName":
				next.WorkerName = v
			case "runtime":
				if strings.EqualFold(v, runtimeCopaw) && !strings.EqualFold(worker.Runtime, runtimeCopaw) {
					h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeDeprecatedRuntime, "switching runtime to \"copaw\" is no longer supported; migrate the worker to \"qwenpaw\" instead")
					return
				}
				if !strings.EqualFold(worker.Runtime, v) {
					if rawImg, ok := rawField(body, "image"); !ok || jsonNull(rawImg) {
						patch["image"] = json.RawMessage(`""`)
						next.Image = ""
					} else {
						var img string
						if json.Unmarshal(rawImg, &img) == nil && img == "" {
							patch["image"] = json.RawMessage(`""`)
							next.Image = ""
						}
					}
				}
				next.Runtime = v
			case "image":
				next.Image = v
			case "identity":
				next.Identity = v
			case "soul":
				next.Soul = v
			case "agents":
				next.Agents = v
			case "package":
				next.PackageRef = v
			}
			patch[field] = raw
		}
	}
	if raw, ok := rawField(body, "skills"); ok {
		var skills []string
		if err := json.Unmarshal(raw, &skills); err != nil {
			h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid skills")
			return
		}
		patch["skills"] = raw
		next.Skills = skills
	}
	for _, field := range []string{"remoteSkills", "expose", "channelPolicy", "resources"} {
		if raw, ok := rawField(body, field); ok {
			if !json.Valid(raw) {
				h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid "+field)
				return
			}
			patch[field] = raw
			switch field {
			case "remoteSkills":
				next.RemoteSkills = raw
			case "expose":
				next.Expose = raw
			case "channelPolicy":
				next.ChannelPolicy = raw
			case "resources":
				next.Resources = raw
			}
		}
	}
	if raw, ok := rawField(body, "containerManaged"); ok {
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid containerManaged")
			return
		}
		patch["containerManaged"] = raw
		next.ContainerManaged = v
	}
	if raw, ok := rawField(body, "state"); ok {
		v, err := decodeStringPtr(raw, "state")
		if err != nil {
			h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
			return
		}
		patch["state"] = raw
		next.DesiredState = *v
	}

	if h.WorkerPromptSource != nil && patchTouchesPrompt(patch) {
		source, err := h.WorkerPromptSource.WorkerPromptSource(r.Context(), name)
		if err != nil {
			h.fail(w, r, caller, "worker.update", http.StatusBadGateway, httputil.CodeUpstreamUnavailable, "workspace prompt check unavailable")
			return
		}
		if source == "workspace-v1" {
			bad := false
			for _, field := range []string{"soul", "agents", "identity", "package"} {
				if raw, ok := patch[field]; ok {
					var v string
					if json.Unmarshal(raw, &v) == nil && v != "" {
						bad = true
					}
				}
			}
			if raw, ok := patch["runtime"]; ok {
				var v string
				if json.Unmarshal(raw, &v) == nil && v != "" && !strings.EqualFold(v, worker.Runtime) {
					bad = true
				}
			}
			if raw, ok := patch["workerName"]; ok {
				var v string
				if json.Unmarshal(raw, &v) == nil && v != "" && v != worker.WorkerName {
					bad = true
				}
			}
			if bad {
				h.fail(w, r, caller, "worker.update", http.StatusConflict, httputil.CodeAlreadyExists, "workspace prompt Agents require the prompt endpoint and their existing storage identity and runtime")
				return
			}
		}
	}

	rawPatch, err := json.Marshal(patch)
	if err != nil {
		h.fail(w, r, caller, "worker.update", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	updated, err := h.WorkerPatch.UpdateSpecPatch(r.Context(), name, next, worker.Version, h.auditMeta(r, caller, "worker.update"), rawPatch)
	if errors.Is(err, ErrConflict) {
		h.fail(w, r, caller, "worker.update", http.StatusConflict, httputil.CodeAlreadyExists, "update worker: version conflict")
		return
	}
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "worker.update", http.StatusNotFound, httputil.CodeNotFound, "update worker: not found")
		return
	}
	if err != nil {
		h.logger().Error("update worker failed", "worker", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "worker.update", http.StatusInternalServerError, httputil.CodeInternal, "update worker: internal error")
		return
	}
	bodyBytes, err := updated.ResponseBytes(caller)
	if err != nil {
		h.fail(w, r, caller, "worker.update", http.StatusInternalServerError, httputil.CodeInternal, "update worker: internal error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(bodyBytes)
}

func patchTouchesPrompt(patch map[string]json.RawMessage) bool {
	for _, key := range []string{"soul", "agents", "identity", "package", "runtime", "workerName"} {
		if _, ok := patch[key]; ok {
			return true
		}
	}
	return false
}

// UpdateWorkerAdminHTTP exposes the admin/manager native update handler.
func (h *Handler) UpdateWorkerAdminHTTP() http.HandlerFunc { return h.updateWorkerAdmin }
