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

var humanCapabilities = map[string]struct{}{
	"full_access":      {},
	"channel_secrets":  {},
	"external_sources": {},
	"approval_policy":  {},
	"file_sync":        {},
	"secret_reveal":    {},
}

func validateHumanName(name string) error {
	if name == "" {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidName, Message: "human name is required"}
	}
	if len(name) > 253 {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidName, Message: fmt.Sprintf("invalid human name: %q", name)}
	}
	return nil
}

func validateHumanCapabilities(caps []string) error {
	var invalid []string
	for _, c := range caps {
		if _, ok := humanCapabilities[c]; !ok {
			invalid = append(invalid, c)
		}
	}
	if len(invalid) > 0 {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest,
			Message: "capabilities contains unknown value(s) " + strings.Join(invalid, ", ")}
	}
	return nil
}

func validateHumanModelAccessRaw(raw json.RawMessage) error {
	if len(raw) == 0 || jsonNull(raw) {
		return nil
	}
	var spec ModelAccessSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: "invalid modelAccess"}
	}
	if len(spec.Scopes) > 50 {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: "modelAccess.scopes: at most 50 scopes"}
	}
	roles := map[string]bool{}
	cliSet := map[string]bool{"qwen-code": true, "opencode": true, "qoder": true}
	checkEntries := func(entries []ModelAccessEntry, label string) error {
		if len(entries) > 200 {
			return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: label + ": at most 200 entries"}
		}
		seen := map[string]bool{}
		for _, e := range entries {
			p, m := strings.TrimSpace(e.Provider), strings.TrimSpace(e.Model)
			if p == "" || m == "" {
				return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: label + ": entry with empty provider or model"}
			}
			if seen[m] {
				return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: label + ": duplicate model " + m}
			}
			seen[m] = true
		}
		return nil
	}
	for i, sc := range spec.Scopes {
		if sc.Role != "" && sc.Role != "*" && sc.Role != "team_leader" && sc.Role != "worker" {
			return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: fmt.Sprintf("modelAccess.scopes[%d].role is invalid", i)}
		}
		hasInline := sc.Main != nil || sc.Spawn != nil || len(sc.CodingCli) > 0
		if sc.Table != "" && hasInline {
			return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: fmt.Sprintf("modelAccess.scopes[%d]: table and inline surfaces are mutually exclusive", i)}
		}
		if sc.Table == "" && !hasInline {
			return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: fmt.Sprintf("modelAccess.scopes[%d]: a scope needs a table or an inline surface", i)}
		}
		role := sc.Role
		if role == "" {
			role = "*"
		}
		if roles[role] {
			return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: fmt.Sprintf("modelAccess.scopes[%d]: duplicate role %q", i, sc.Role)}
		}
		roles[role] = true
		if sc.Main != nil {
			if err := checkEntries(sc.Main.Entries, fmt.Sprintf("modelAccess.scopes[%d].main", i)); err != nil {
				return err
			}
		}
		if sc.Spawn != nil {
			if err := checkEntries(sc.Spawn.Entries, fmt.Sprintf("modelAccess.scopes[%d].spawn", i)); err != nil {
				return err
			}
		}
		if len(sc.CodingCli) > 3 {
			return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: fmt.Sprintf("modelAccess.scopes[%d]: codingCli at most 3", i)}
		}
		seenCLI := map[string]bool{}
		for _, c := range sc.CodingCli {
			if !cliSet[c.CLI] {
				return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: fmt.Sprintf("modelAccess.scopes[%d].codingCli: unknown cli %q", i, c.CLI)}
			}
			if seenCLI[c.CLI] {
				return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidRequest, Message: fmt.Sprintf("modelAccess.scopes[%d].codingCli: duplicate cli %q", i, c.CLI)}
			}
			seenCLI[c.CLI] = true
			if err := checkEntries(c.Entries, fmt.Sprintf("modelAccess.scopes[%d].codingCli[%s]", i, c.CLI)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *Handler) humanCaller(w http.ResponseWriter, r *http.Request, action string) (*identity.Identity, bool) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, action, http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return nil, false
	}
	if !CanReadHumans(caller) {
		h.fail(w, r, caller, action, http.StatusForbidden, httputil.CodeForbidden, "authorization denied: only admin/manager can write humans")
		return nil, false
	}
	return caller, true
}

func (h *Handler) validateHumanSpecMap(w http.ResponseWriter, r *http.Request, caller *identity.Identity, action string, spec map[string]json.RawMessage) bool {
	if raw, ok := spec["displayName"]; ok && !jsonNull(raw) {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid displayName")
			return false
		}
	}
	if raw, ok := spec["permissionLevel"]; ok && !jsonNull(raw) {
		var v int
		if err := json.Unmarshal(raw, &v); err != nil || v < 1 || v > 3 {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "permissionLevel must be 1 (admin), 2 (team), or 3 (worker)")
			return false
		}
	}
	for _, key := range []string{"canCreateTeams", "canCreateWorkers"} {
		if raw, ok := spec[key]; ok && !jsonNull(raw) {
			var v bool
			if err := json.Unmarshal(raw, &v); err != nil {
				h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid "+key)
				return false
			}
		}
	}
	for _, key := range []string{"maxTeams", "maxWorkers"} {
		if raw, ok := spec[key]; ok && !jsonNull(raw) {
			var v int
			if err := json.Unmarshal(raw, &v); err != nil || v < 0 {
				h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, key+" must be a non-negative integer")
				return false
			}
		}
	}
	if raw, ok := spec["workspaceQuotaBytes"]; ok && !jsonNull(raw) {
		var v int64
		if err := json.Unmarshal(raw, &v); err != nil || v < 0 {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "workspaceQuotaBytes must be a non-negative integer")
			return false
		}
	}
	if raw, ok := spec["workspaceFileAccess"]; ok && !jsonNull(raw) {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil || (v != "" && v != "read" && v != "readwrite") {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "workspaceFileAccess must be read or readwrite")
			return false
		}
	}
	if raw, ok := spec["workspaceAccess"]; ok && !jsonNull(raw) {
		var wa HumanWorkspaceAccess
		if err := json.Unmarshal(raw, &wa); err != nil {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid workspaceAccess")
			return false
		}
		if err := validateHumanWorkspaceAccess(&wa); err != nil {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
			return false
		}
	}
	if raw, ok := spec["capabilities"]; ok && !jsonNull(raw) {
		var caps []string
		if err := json.Unmarshal(raw, &caps); err != nil {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid capabilities")
			return false
		}
		if err := validateHumanCapabilities(caps); err != nil {
			h.writeValidationError(w, r, caller, action, err)
			return false
		}
	}
	if err := validateHumanModelAccessRaw(spec["modelAccess"]); err != nil {
		h.writeValidationError(w, r, caller, action, err)
		return false
	}
	if raw, ok := spec["modelAccess"]; ok && !jsonNull(raw) && h.ModelAccessTables != nil {
		var access ModelAccessSpec
		if err := json.Unmarshal(raw, &access); err == nil {
			var missing []string
			for _, sc := range access.Scopes {
				if strings.TrimSpace(sc.Table) == "" {
					continue
				}
				if _, err := h.ModelAccessTables.GetModelAccessTable(r.Context(), strings.TrimSpace(sc.Table)); errors.Is(err, ErrNotFound) {
					missing = append(missing, sc.Table)
				} else if err != nil {
					h.fail(w, r, caller, action, http.StatusInternalServerError, httputil.CodeInternal, "validate modelAccess tables: internal error")
					return false
				}
			}
			if len(missing) > 0 {
				h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest,
					"modelAccess references missing model access tables: "+strings.Join(missing, ", "))
				return false
			}
		}
	}
	// References are validated against the service projections when those
	// stores are wired; main wires both TeamStore and Worker Store.
	if raw, ok := spec["accessibleTeams"]; ok && !jsonNull(raw) {
		var teams []string
		if err := json.Unmarshal(raw, &teams); err != nil {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid accessibleTeams")
			return false
		}
		if h.Teams != nil {
			var missing []string
			for _, name := range teams {
				if name == "" {
					continue
				}
				if _, err := h.Teams.GetTeam(r.Context(), name); errors.Is(err, ErrNotFound) {
					missing = append(missing, name)
				} else if err != nil {
					h.fail(w, r, caller, action, http.StatusInternalServerError, httputil.CodeInternal, "validate accessibleTeams: internal error")
					return false
				}
			}
			if len(missing) > 0 {
				h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest,
					"accessibleTeams references missing teams: "+strings.Join(missing, ", "))
				return false
			}
		}
	}
	if raw, ok := spec["accessibleWorkers"]; ok && !jsonNull(raw) {
		var workers []string
		if err := json.Unmarshal(raw, &workers); err != nil {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid accessibleWorkers")
			return false
		}
		if h.Store != nil {
			var missing []string
			for _, name := range workers {
				if name == "" {
					continue
				}
				if _, err := h.Store.Get(r.Context(), name); errors.Is(err, ErrNotFound) {
					missing = append(missing, name)
				} else if err != nil {
					h.fail(w, r, caller, action, http.StatusInternalServerError, httputil.CodeInternal, "validate accessibleWorkers: internal error")
					return false
				}
			}
			if len(missing) > 0 {
				h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest,
					"accessibleWorkers references missing workers: "+strings.Join(missing, ", "))
				return false
			}
		}
	}
	return true
}

func (h *Handler) createHuman(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.humanCaller(w, r, "human.create")
	if !ok {
		return
	}
	var body map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)).Decode(&body); err != nil {
		h.fail(w, r, caller, "human.create", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON: "+err.Error())
		return
	}
	name := ""
	if raw, ok := body["name"]; ok && !jsonNull(raw) {
		_ = json.Unmarshal(raw, &name)
	}
	if err := validateHumanName(name); err != nil {
		h.writeValidationError(w, r, caller, "human.create", err)
		return
	}
	spec := map[string]json.RawMessage{}
	for _, key := range []string{"displayName", "email", "permissionLevel", "accessibleTeams", "accessibleWorkers", "note", "modelAccess", "workspaceFileAccess", "workspaceQuotaBytes", "workspaceAccess", "canCreateTeams", "maxTeams", "canCreateWorkers", "maxWorkers"} {
		if raw, ok := body[key]; ok && !jsonNull(raw) {
			spec[key] = raw
		}
	}
	if _, ok := spec["permissionLevel"]; !ok {
		spec["permissionLevel"] = json.RawMessage(`2`)
	}
	if !h.validateHumanSpecMap(w, r, caller, "human.create", spec) {
		return
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		h.fail(w, r, caller, "human.create", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	rec, err := h.HumanWrite.CreateHumanNative(r.Context(), name, rawSpec)
	if errors.Is(err, ErrConflict) {
		h.fail(w, r, caller, "human.create", http.StatusConflict, httputil.CodeAlreadyExists, "human already exists")
		return
	}
	if err != nil {
		h.logger().Error("create human failed", "human", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "human.create", http.StatusInternalServerError, httputil.CodeInternal, "create human: internal error")
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, rec.Response(true))
}

func (h *Handler) updateHuman(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.humanCaller(w, r, "human.update")
	if !ok {
		return
	}
	name := r.PathValue("name")
	if err := validateHumanName(name); err != nil {
		h.writeValidationError(w, r, caller, "human.update", err)
		return
	}
	var body map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)).Decode(&body); err != nil {
		h.fail(w, r, caller, "human.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON: "+err.Error())
		return
	}
	rec, err := h.Humans.GetHumanByUsername(r.Context(), name)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "human.update", http.StatusNotFound, httputil.CodeNotFound, "update human: not found")
		return
	}
	if err != nil {
		h.logger().Error("read human for update failed", "human", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "human.update", http.StatusInternalServerError, httputil.CodeInternal, "update human: internal error")
		return
	}
	spec, err := humanSpecMap(rec.Document)
	if err != nil {
		h.logger().Error("decode human spec failed", "human", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "human.update", http.StatusInternalServerError, httputil.CodeInternal, "update human: internal error")
		return
	}
	for _, key := range []string{"displayName", "email", "permissionLevel", "accessibleTeams", "accessibleWorkers", "note", "capabilities", "modelAccess", "workspaceFileAccess", "workspaceQuotaBytes", "workspaceAccess", "canCreateTeams", "maxTeams", "canCreateWorkers", "maxWorkers"} {
		if raw, ok := body[key]; ok && !jsonNull(raw) {
			spec[key] = raw
		}
	}
	if !h.validateHumanSpecMap(w, r, caller, "human.update", spec) {
		return
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		h.fail(w, r, caller, "human.update", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	rec, err = h.HumanWrite.UpdateHumanNative(r.Context(), name, rawSpec)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "human.update", http.StatusNotFound, httputil.CodeNotFound, "update human: not found")
		return
	}
	if err != nil {
		h.logger().Error("update human failed", "human", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "human.update", http.StatusInternalServerError, httputil.CodeInternal, "update human: internal error")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, rec.Response(true))
}

func (h *Handler) deleteHuman(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.humanCaller(w, r, "human.delete")
	if !ok {
		return
	}
	name := r.PathValue("name")
	if err := validateHumanName(name); err != nil {
		h.writeValidationError(w, r, caller, "human.delete", err)
		return
	}
	err := h.HumanWrite.DeleteHumanNative(r.Context(), name)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "human.delete", http.StatusNotFound, httputil.CodeNotFound, "delete human: not found")
		return
	}
	if err != nil {
		h.logger().Error("delete human failed", "human", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "human.delete", http.StatusInternalServerError, httputil.CodeInternal, "delete human: internal error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// updateHumanQuota serves PUT /api/v1/humans/{name}/quota. quotaBytes is
// required: a number sets the workspace budget, null removes the field
// (unlimited). The Human raw spec remains the authority; the controller
// reconciles its usage ledger after this metadata write.
func (h *Handler) updateHumanQuota(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.humanCaller(w, r, "human.quota")
	if !ok {
		return
	}
	name := r.PathValue("name")
	if err := validateHumanName(name); err != nil {
		h.writeValidationError(w, r, caller, "human.quota", err)
		return
	}
	var body map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)).Decode(&body); err != nil {
		h.fail(w, r, caller, "human.quota", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON: "+err.Error())
		return
	}
	raw, present := body["quotaBytes"]
	if !present {
		h.fail(w, r, caller, "human.quota", http.StatusBadRequest, httputil.CodeInvalidRequest, "quotaBytes is required")
		return
	}
	rec, err := h.Humans.GetHumanByUsername(r.Context(), name)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "human.quota", http.StatusNotFound, httputil.CodeNotFound, "update human quota: not found")
		return
	}
	if err != nil {
		h.logger().Error("read human for quota update failed", "human", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "human.quota", http.StatusInternalServerError, httputil.CodeInternal, "update human quota: internal error")
		return
	}
	spec, err := humanSpecMap(rec.Document)
	if err != nil {
		h.logger().Error("decode human spec for quota update failed", "human", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "human.quota", http.StatusInternalServerError, httputil.CodeInternal, "update human quota: internal error")
		return
	}
	var quota *int64
	if string(raw) != "null" {
		var v int64
		if err := json.Unmarshal(raw, &v); err != nil || v < 0 {
			h.fail(w, r, caller, "human.quota", http.StatusBadRequest, httputil.CodeInvalidRequest, "quotaBytes must be a non-negative integer or null")
			return
		}
		quota = &v
		spec["workspaceQuotaBytes"] = raw
	} else {
		delete(spec, "workspaceQuotaBytes")
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		h.fail(w, r, caller, "human.quota", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	if _, err := h.HumanWrite.UpdateHumanNative(r.Context(), name, rawSpec); err != nil {
		if errors.Is(err, ErrNotFound) {
			h.fail(w, r, caller, "human.quota", http.StatusNotFound, httputil.CodeNotFound, "update human quota: not found")
			return
		}
		h.logger().Error("update human quota failed", "human", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "human.quota", http.StatusInternalServerError, httputil.CodeInternal, "update human quota: internal error")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"quotaBytes": quota})
}
