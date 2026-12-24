package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

var teamWriteGitHubRepository = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9_.-]+$`)

func validateTeamName(name string) error {
	if name == "" {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidName, Message: "team name is required"}
	}
	if len(name) > 253 {
		return &HTTPError{Status: http.StatusBadRequest, Code: httputil.CodeInvalidName, Message: fmt.Sprintf("invalid team name: %q", name)}
	}
	return nil
}

func (h *Handler) teamCaller(w http.ResponseWriter, r *http.Request, action string) (*identity.Identity, bool) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, action, http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return nil, false
	}
	if !CanListManagers(caller) && !(action == "team.create" && CanCreateTeam(caller)) {
		h.fail(w, r, caller, action, http.StatusForbidden, httputil.CodeForbidden, "authorization denied: only admin/manager can write teams")
		return nil, false
	}
	return caller, true
}

func (h *Handler) validateTeamSpecMap(w http.ResponseWriter, r *http.Request, caller *identity.Identity, action string, spec map[string]json.RawMessage, create bool) bool {
	if raw, ok := spec["githubRepository"]; ok && !jsonNull(raw) {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil || (v != "" && (len(v) > 256 || !teamWriteGitHubRepository.MatchString(v))) {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "githubRepository must be a GitHub owner/repository")
			return false
		}
	}
	if raw, ok := spec["leaderResponsibilities"]; ok && !jsonNull(raw) {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil || utf8.RuneCountInString(v) > 4000 {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "leaderResponsibilities must be at most 4000 characters")
			return false
		}
	}
	var members []TeamWorkerRef
	if raw, ok := spec["workerMembers"]; ok && !jsonNull(raw) {
		if err := json.Unmarshal(raw, &members); err != nil {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid workerMembers")
			return false
		}
	} else if create {
		h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "workerMembers is required")
		return false
	}
	if create && len(members) == 0 {
		h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "workerMembers is required")
		return false
	}
	for _, m := range members {
		if m.Role != "team_leader" && m.Role != "worker" {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, fmt.Sprintf("worker %q has invalid role %q", m.Name, m.Role))
			return false
		}
		if h.Store != nil {
			if _, err := h.Store.Get(r.Context(), m.Name); errors.Is(err, ErrNotFound) {
				h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, fmt.Sprintf("workerMembers references missing worker: %s", m.Name))
				return false
			} else if err != nil {
				h.fail(w, r, caller, action, http.StatusInternalServerError, httputil.CodeInternal, "validate workerMembers: internal error")
				return false
			}
		}
	}
	if raw, ok := spec["externalAgentMembers"]; ok && !jsonNull(raw) {
		var refs []TeamExternalAgentRef
		if err := json.Unmarshal(raw, &refs); err != nil {
			h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid externalAgentMembers")
			return false
		}
		seen := make(map[string]struct{}, len(refs))
		for i, ref := range refs {
			name := strings.TrimSpace(ref.Name)
			if name == "" {
				h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, fmt.Sprintf("externalAgentMembers[%d].name must not be empty", i))
				return false
			}
			if _, dup := seen[name]; dup {
				h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, fmt.Sprintf("duplicate externalAgentMembers name %q", name))
				return false
			}
			seen[name] = struct{}{}
			if ref.Role != "" && ref.Role != "worker" && ref.Role != "assistant" {
				h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, fmt.Sprintf("external agent %q has invalid role %q", name, ref.Role))
				return false
			}
			for _, m := range members {
				if m.Name == name {
					h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, fmt.Sprintf("externalAgentMembers name %q collides with workerMembers", name))
					return false
				}
			}
		}
	}
	if raw, ok := spec["admin"]; ok {
		if jsonNull(raw) {
			if create {
				h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "admin.name is required (existing Human resource name)")
				return false
			}
		} else {
			var admin TeamAdminSpec
			if err := json.Unmarshal(raw, &admin); err != nil || strings.TrimSpace(admin.Name) == "" {
				h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "admin.name is required (existing Human resource name)")
				return false
			}
			if h.Humans != nil {
				if _, err := h.Humans.GetHumanByUsername(r.Context(), strings.TrimSpace(admin.Name)); errors.Is(err, ErrNotFound) {
					h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "admin.name must reference an existing Human")
					return false
				} else if err != nil {
					h.fail(w, r, caller, action, http.StatusInternalServerError, httputil.CodeInternal, "validate admin: internal error")
					return false
				}
			}
		}
	} else if create {
		h.fail(w, r, caller, action, http.StatusBadRequest, httputil.CodeInvalidRequest, "admin.name is required (existing Human resource name)")
		return false
	}
	return true
}

var teamCreateFields = []string{
	"description", "teamName", "gitHubRepository", "githubRepository", "leaderResponsibilities", "admin",
	"humanMembers", "workerMembers", "allowLeaderPromptEdit", "heartbeatEvery", "subagentModel",
	"llmStreamFirstContentTimeout", "llmStreamIdleTimeout", "llmMaxRetries", "llmBackoffBase", "llmBackoffCap",
	"llmMaxConcurrent", "llmMaxQpm", "llmRateLimitPause", "llmRateLimitJitter", "llmAcquireTimeout",
	"peerMentions", "channelPolicy",
}

func (h *Handler) createTeam(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.teamCaller(w, r, "team.create")
	if !ok {
		return
	}
	var body map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)).Decode(&body); err != nil {
		h.fail(w, r, caller, "team.create", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON: "+err.Error())
		return
	}
	name := ""
	if raw, ok := body["name"]; ok && !jsonNull(raw) {
		_ = json.Unmarshal(raw, &name)
	}
	if err := validateTeamName(name); err != nil {
		h.writeValidationError(w, r, caller, "team.create", err)
		return
	}
	spec := map[string]json.RawMessage{}
	for _, key := range teamCreateFields {
		if raw, ok := body[key]; ok && !jsonNull(raw) {
			spec[key] = raw
		}
	}
	if !h.validateTeamSpecMap(w, r, caller, "team.create", spec, true) {
		return
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		h.fail(w, r, caller, "team.create", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	createdBy := ""
	if caller.Role == identity.RoleHuman && caller.HumanPermissionLevel == 2 {
		if !caller.CanCreateTeams {
			h.fail(w, r, caller, "team.create", http.StatusForbidden, httputil.CodeForbidden, "L2 human is not allowed to create teams")
			return
		}
		if caller.MaxTeams > 0 && h.CreationQuota != nil {
			count, err := h.CreationQuota.CountTeamsCreatedBy(r.Context(), caller.Username)
			if err != nil {
				h.logger().Error("count team creators failed", "human", caller.Username, "err", err)
				h.fail(w, r, caller, "team.create", http.StatusInternalServerError, httputil.CodeInternal, "team quota check failed")
				return
			}
			if count >= caller.MaxTeams {
				h.fail(w, r, caller, "team.create", http.StatusForbidden, httputil.CodeForbidden,
					fmt.Sprintf("team creation quota exceeded (%d/%d)", count, caller.MaxTeams))
				return
			}
		}
		createdBy = caller.Username
	}
	rec, err := h.TeamWrite.CreateTeamNative(r.Context(), name, rawSpec, createdBy)
	if errors.Is(err, ErrConflict) {
		h.fail(w, r, caller, "team.create", http.StatusConflict, httputil.CodeAlreadyExists, "team already exists")
		return
	}
	if err != nil {
		h.logger().Error("create team failed", "team", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "team.create", http.StatusInternalServerError, httputil.CodeInternal, "create team: internal error")
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, rec.Response())
}

func (h *Handler) updateTeam(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.teamCaller(w, r, "team.update")
	if !ok {
		return
	}
	name := r.PathValue("name")
	if err := validateTeamName(name); err != nil {
		h.writeValidationError(w, r, caller, "team.update", err)
		return
	}
	var body map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)).Decode(&body); err != nil {
		h.fail(w, r, caller, "team.update", http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid JSON: "+err.Error())
		return
	}
	rec, err := h.Teams.GetTeam(r.Context(), name)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "team.update", http.StatusNotFound, httputil.CodeNotFound, "update team: not found")
		return
	}
	if err != nil {
		h.logger().Error("read team for update failed", "team", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "team.update", http.StatusInternalServerError, httputil.CodeInternal, "update team: internal error")
		return
	}
	spec, err := teamSpecMap(rec.Document)
	if err != nil {
		h.fail(w, r, caller, "team.update", http.StatusInternalServerError, httputil.CodeInternal, "update team: internal error")
		return
	}
	for _, key := range []string{"description", "teamName", "githubRepository", "leaderResponsibilities", "humanMembers", "workerMembers", "externalAgentMembers", "allowLeaderPromptEdit", "heartbeatEvery", "subagentModel", "llmStreamFirstContentTimeout", "llmStreamIdleTimeout", "llmMaxRetries", "llmBackoffBase", "llmBackoffCap", "llmMaxConcurrent", "llmMaxQpm", "llmRateLimitPause", "llmRateLimitJitter", "llmAcquireTimeout", "peerMentions", "channelPolicy"} {
		if raw, ok := body[key]; ok && !jsonNull(raw) {
			spec[key] = raw
		}
	}
	if raw, ok := body["admin"]; ok {
		if jsonNull(raw) {
			delete(spec, "admin")
		} else {
			spec["admin"] = raw
		}
	}
	if !h.validateTeamSpecMap(w, r, caller, "team.update", spec, false) {
		return
	}
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		h.fail(w, r, caller, "team.update", http.StatusBadRequest, httputil.CodeInvalidRequest, err.Error())
		return
	}
	rec, err = h.TeamWrite.UpdateTeamNative(r.Context(), name, rawSpec)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "team.update", http.StatusNotFound, httputil.CodeNotFound, "update team: not found")
		return
	}
	if err != nil {
		h.logger().Error("update team failed", "team", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "team.update", http.StatusInternalServerError, httputil.CodeInternal, "update team: internal error")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, rec.Response())
}

func (h *Handler) deleteTeam(w http.ResponseWriter, r *http.Request) {
	caller, ok := h.teamCaller(w, r, "team.delete")
	if !ok {
		return
	}
	name := r.PathValue("name")
	if err := validateTeamName(name); err != nil {
		h.writeValidationError(w, r, caller, "team.delete", err)
		return
	}
	err := h.TeamWrite.DeleteTeamNative(r.Context(), name)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "team.delete", http.StatusNotFound, httputil.CodeNotFound, "delete team: not found")
		return
	}
	if err != nil {
		h.logger().Error("delete team failed", "team", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "team.delete", http.StatusInternalServerError, httputil.CodeInternal, "delete team: internal error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
