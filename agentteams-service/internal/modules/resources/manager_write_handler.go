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

var managerReservedEnvKeys = map[string]struct{}{
	"AGENTTEAMS_MANAGER_NAME":                {},
	"AGENTTEAMS_MANAGER_GATEWAY_KEY":         {},
	"AGENTTEAMS_MANAGER_PASSWORD":            {},
	"AGENTTEAMS_MANAGER_MATRIX_TOKEN":        {},
	"AGENTTEAMS_FS_ACCESS_KEY":               {},
	"AGENTTEAMS_FS_SECRET_KEY":               {},
	"OPENCLAW_DISABLE_BONJOUR":               {},
	"OPENCLAW_MDNS_HOSTNAME":                 {},
	"HOME":                                   {},
	"AGENTTEAMS_RUNTIME":                     {},
	"AGENTTEAMS_DEFAULT_MODEL":               {},
	"AGENTTEAMS_MANAGER_RUNTIME":             {},
	"AGENTTEAMS_AGENT_ROLE":                  {},
	"AGENTTEAMS_WORKER_ROLE":                 {},
	"AGENTTEAMS_WORKER_NAME":                 {},
	"AGENTTEAMS_WORKER_CR_NAME":              {},
	"AGENTTEAMS_WORKER_HOME":                 {},
	"AGENTTEAMS_WORKER_MATRIX_TOKEN":         {},
	"AGENTTEAMS_WORKER_GATEWAY_KEY":          {},
	"AGENTTEAMS_WORKER_ROOM_ID":              {},
	"AGENTTEAMS_CONSOLE_PORT":                {},
	"AGENTTEAMS_MANAGER_HEARTBEAT_INTERVAL":  {},
	"AGENTTEAMS_MANAGER_WORKER_IDLE_TIMEOUT": {},
	"AGENTTEAMS_MANAGER_NOTIFY_CHANNEL":      {},
}

func validateManagerName(name string) error {
	if name == "" {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidName, Message: "manager name is required"}
	}
	if len(name) > 253 || !workerNameRE.MatchString(name) {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidName, Message: fmt.Sprintf("invalid manager name: %q", name)}
	}
	return nil
}

func validateManagerEnv(env map[string]string) error {
	if err := ValidateEnv(env, true); err != nil {
		return err
	}
	for key := range env {
		if _, reserved := managerReservedEnvKeys[key]; reserved {
			return &HTTPError{
				Status:  http.StatusBadRequest,
				Code:    httputil.CodeInvalidEnv,
				Message: "environment variable is controlled by the system: " + key,
			}
		}
	}
	return nil
}

type managerMCPLite struct {
	Name      string `json:"name"`
	Approvals *struct {
		Tools string `json:"tools"`
		Mode  string `json:"mode"`
	} `json:"approvals"`
}

func validateManagerMCPRaw(raw json.RawMessage) error {
	if len(raw) == 0 || jsonNull(raw) {
		return nil
	}
	var servers []managerMCPLite
	if err := json.Unmarshal(raw, &servers); err != nil {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: "invalid mcpServers: " + err.Error()}
	}
	for _, server := range servers {
		p := server.Approvals
		if p == nil {
			continue
		}
		if p.Tools != "*" || (p.Mode != "ask" && p.Mode != "allow") {
			return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest,
				Message: fmt.Sprintf("MCP %s approvals require tools '*' and mode ask or allow", server.Name)}
		}
	}
	return nil
}

func validateManagerSpec(spec map[string]json.RawMessage) error {
	model := ""
	if raw, ok := spec["model"]; ok && !jsonNull(raw) {
		if err := json.Unmarshal(raw, &model); err != nil {
			return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: "invalid model"}
		}
	}
	if strings.TrimSpace(model) == "" {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: "model is required"}
	}
	approval := ""
	if raw, ok := spec["approvalMode"]; ok && !jsonNull(raw) {
		if err := json.Unmarshal(raw, &approval); err != nil {
			return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: "invalid approvalMode"}
		}
	}
	if approval != "" && approval != "ask" && approval != "allow" {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: "approvalMode must be ask or allow"}
	}
	return validateManagerMCPRaw(spec["mcpServers"])
}

func managerSpecString(spec map[string]json.RawMessage, key string) string {
	raw, ok := spec[key]
	if !ok || jsonNull(raw) {
		return ""
	}
	var v string
	_ = json.Unmarshal(raw, &v)
	return v
}

func applyManagerRawString(body map[string]json.RawMessage, key string, spec map[string]json.RawMessage, allowEmpty bool) error {
	raw, ok := body[key]
	if !ok || jsonNull(raw) {
		return nil
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: "invalid " + key}
	}
	if !allowEmpty && v == "" {
		return nil
	}
	spec[key] = raw
	return nil
}

func (h *Handler) managerCreateCaller(w http.ResponseWriter, r *http.Request) (*identity.Identity, bool) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "manager.create", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return nil, false
	}
	if !CanListManagers(caller) {
		h.fail(w, r, caller, "manager.create", http.StatusForbidden, httputil.CodeForbidden, "authorization denied: manager write is admin/manager only")
		return nil, false
	}
	return caller, true
}

// createManager is the native Manager POST path. It writes a service-owned
// Manager document and manager_provision outbox row in one transaction.
func (h *Handler) createManager(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.managerCreateCaller(w, r)
	if !ok {
		return
	}
	var body map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)).Decode(&body); err != nil {
		h.fail(w, r, caller, "manager.create", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON: "+err.Error())
		return
	}
	name := ""
	if raw, ok := body["name"]; ok && !jsonNull(raw) {
		_ = json.Unmarshal(raw, &name)
	}
	if err := validateManagerName(name); err != nil {
		h.writeValidationError(w, r, caller, "manager.create", err)
		return
	}
	spec := map[string]json.RawMessage{}
	for _, key := range []string{"approvalMode", "model", "modelProvider", "runtime", "image", "soul", "agents", "skills", "mcpServers", "package", "config", "state", "resources"} {
		raw, ok := body[key]
		if !ok || jsonNull(raw) {
			continue
		}
		spec[key] = raw
	}
	if err := validateManagerSpec(spec); err != nil {
		h.writeValidationError(w, r, caller, "manager.create", err)
		return
	}
	if raw, ok := spec["skills"]; ok {
		var skills []string
		if err := json.Unmarshal(raw, &skills); err != nil {
			h.fail(w, r, caller, "manager.create", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid skills")
			return
		}
	}
	for _, key := range []string{"config", "resources"} {
		if raw, ok := spec[key]; ok && !jsonNull(raw) {
			var object map[string]json.RawMessage
			if err := json.Unmarshal(raw, &object); err != nil {
				h.fail(w, r, caller, "manager.create", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid "+key)
				return
			}
		}
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		h.fail(w, r, caller, "manager.create", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	rec, err := h.ManagerWrite.CreateManager(r.Context(), name, rawSpec)
	if errors.Is(err, ErrConflict) {
		h.fail(w, r, caller, "manager.create", http.StatusConflict, httputil.CodeAlreadyExists, "manager already exists")
		return
	}
	if err != nil {
		h.logger().Error("create manager failed", "manager", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "manager.create", http.StatusInternalServerError, httputil.CodeInternal, "create manager: internal error")
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, h.managerResponse(r, caller, rec, false))
}

// updateManager is the native Manager PUT path. It overlays only fields
// present in the request onto the existing spec, preserving CR-only fields.
func (h *Handler) updateManager(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "manager.update", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return
	}
	if !CanListManagers(caller) {
		h.fail(w, r, caller, "manager.update", http.StatusForbidden, httputil.CodeForbidden, "authorization denied: manager write is admin/manager only")
		return
	}
	name := r.PathValue("name")
	if err := validateManagerName(name); err != nil {
		h.writeValidationError(w, r, caller, "manager.update", err)
		return
	}
	var body map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)).Decode(&body); err != nil {
		h.fail(w, r, caller, "manager.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON: "+err.Error())
		return
	}
	rec, err := h.Managers.GetManager(r.Context(), name)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "manager.update", http.StatusNotFound, httputil.CodeNotFound, "update manager: not found")
		return
	}
	if err != nil {
		h.logger().Error("read manager for update failed", "manager", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "manager.update", http.StatusInternalServerError, httputil.CodeInternal, "update manager: internal error")
		return
	}
	spec, err := managerSpecMap(rec.Document)
	if err != nil {
		h.logger().Error("decode manager spec failed", "manager", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "manager.update", http.StatusInternalServerError, httputil.CodeInternal, "update manager: internal error")
		return
	}

	// Validate before applying so malformed fields never reach the row.
	var env map[string]string
	if raw, ok := body["env"]; ok && !jsonNull(raw) {
		if err := json.Unmarshal(raw, &env); err != nil {
			h.fail(w, r, caller, "manager.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid env")
			return
		}
		if err := validateManagerEnv(env); err != nil {
			h.writeValidationError(w, r, caller, "manager.update", err)
			return
		}
	}
	if raw, ok := body["skills"]; ok && !jsonNull(raw) {
		var skills []string
		if err := json.Unmarshal(raw, &skills); err != nil {
			h.fail(w, r, caller, "manager.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid skills")
			return
		}
	}
	if err := validateManagerMCPRaw(body["mcpServers"]); err != nil {
		h.writeValidationError(w, r, caller, "manager.update", err)
		return
	}
	for _, key := range []string{"config", "resources"} {
		if raw, ok := body[key]; ok && !jsonNull(raw) {
			var object map[string]json.RawMessage
			if err := json.Unmarshal(raw, &object); err != nil {
				h.fail(w, r, caller, "manager.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid "+key)
				return
			}
		}
	}
	if raw, ok := body["state"]; ok && !jsonNull(raw) {
		var state string
		if err := json.Unmarshal(raw, &state); err != nil {
			h.fail(w, r, caller, "manager.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid state")
			return
		}
	}
	if managerPromptSourceWorkspace(rec.Document) {
		badPrompt := false
		for _, key := range []string{"soul", "agents", "package"} {
			if raw, ok := body[key]; ok && !jsonNull(raw) {
				var v string
				if json.Unmarshal(raw, &v) == nil && v != "" {
					badPrompt = true
				}
			}
		}
		if raw, ok := body["runtime"]; ok && !jsonNull(raw) {
			var runtime string
			if json.Unmarshal(raw, &runtime) == nil && runtime != "" && runtime != managerSpecString(spec, "runtime") {
				badPrompt = true
			}
		}
		if badPrompt {
			h.fail(w, r, caller, "manager.update", http.StatusConflict, httputil.CodeAlreadyExists,
				"workspace prompt Managers require the prompt endpoint and their existing runtime")
			return
		}
	}

	if raw, ok := body["approvalMode"]; ok && !jsonNull(raw) {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			h.fail(w, r, caller, "manager.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid approvalMode")
			return
		}
		spec["approvalMode"] = raw
	}
	if env != nil {
		spec["env"] = body["env"]
	}
	if raw, ok := body["runtime"]; ok && !jsonNull(raw) {
		var runtime string
		if json.Unmarshal(raw, &runtime) == nil && runtime != "" && runtime != managerSpecString(spec, "runtime") {
			if imageRaw, ok := body["image"]; !ok || jsonNull(imageRaw) {
				delete(spec, "image")
			} else {
				var image string
				if json.Unmarshal(imageRaw, &image) == nil && image == "" {
					delete(spec, "image")
				}
			}
		}
	}
	for _, key := range []string{"model", "runtime", "image", "soul", "agents", "package"} {
		if err := applyManagerRawString(body, key, spec, false); err != nil {
			h.writeValidationError(w, r, caller, "manager.update", err)
			return
		}
	}
	if raw, ok := body["modelProvider"]; ok && !jsonNull(raw) {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			h.fail(w, r, caller, "manager.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid modelProvider")
			return
		}
		spec["modelProvider"] = raw
	}
	if raw, ok := body["skills"]; ok && !jsonNull(raw) {
		spec["skills"] = raw
	}
	if raw, ok := body["mcpServers"]; ok && !jsonNull(raw) {
		spec["mcpServers"] = raw
	}
	if raw, ok := body["config"]; ok && !jsonNull(raw) {
		spec["config"] = raw
	}
	if raw, ok := body["state"]; ok && !jsonNull(raw) {
		spec["state"] = raw
	}
	if raw, ok := body["resources"]; ok && !jsonNull(raw) {
		spec["resources"] = raw
	}
	if err := validateManagerSpec(spec); err != nil {
		h.writeValidationError(w, r, caller, "manager.update", err)
		return
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		h.fail(w, r, caller, "manager.update", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	rec, err = h.ManagerWrite.UpdateManager(r.Context(), name, rawSpec)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "manager.update", http.StatusNotFound, httputil.CodeNotFound, "update manager: not found")
		return
	}
	if err != nil {
		h.logger().Error("update manager failed", "manager", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "manager.update", http.StatusInternalServerError, httputil.CodeInternal, "update manager: internal error")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, h.managerResponse(r, caller, rec, true))
}
