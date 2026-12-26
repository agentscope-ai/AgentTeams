package server

import (
	"net/http"
	"regexp"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

var nativeModelID = regexp.MustCompile("^[a-z0-9][a-z0-9._-]{0,95}$")

func validateNativeSelection(w http.ResponseWriter, runtime, model, effort string) bool {
	if runtime != backend.RuntimeAntigravity && (model != "" || effort != "") {
		httputil.WriteError(w, 400, "native model settings require a supported subscription runtime")
		return false
	}
	if model != "" && !nativeModelID.MatchString(model) {
		httputil.WriteError(w, 400, "invalid native model identifier")
		return false
	}
	switch effort {
	case "", "low", "medium", "high", "xhigh":
		return true
	}
	httputil.WriteError(w, 400, "invalid native thinking level")
	return false
}

// Absent values preserve independent overrides. Empty strings restore account defaults.
func patchNativeSelection(w http.ResponseWriter, runtime string, model, effort, nextModel, nextEffort *string) bool {
	if runtime != backend.RuntimeAntigravity {
		if nextModel != nil || nextEffort != nil {
			httputil.WriteError(w, 400, "native settings require an account subscription")
			return false
		}
		*model, *effort = "", ""
		return true
	}
	if nextModel != nil {
		*model = *nextModel
	}
	if nextEffort != nil {
		*effort = *nextEffort
	}
	return validateNativeSelection(w, runtime, *model, *effort)
}

// A catalog is scoped to one existing member. Never return an authorization
// result, the CLI transcript, or a catalog from another account as a fallback.
func (s *secureInputs) nativeModels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	caller := auth.CallerFromContext(r.Context())
	if caller == nil || (caller.Role != auth.RoleAdmin && caller.Role != auth.RoleManager) {
		httputil.WriteError(w, 403, "administrator or manager required")
		return
	}
	spec := secureInputSpec{Provider: r.PathValue("provider"), Name: r.PathValue("name")}
	binding, _, err := s.nativeTarget(r.Context(), spec)
	if err != nil {
		httputil.WriteError(w, 404, "subscription member unavailable")
		return
	}
	id, err := randomHex(16)
	if err != nil {
		httputil.WriteError(w, 500, "catalog unavailable")
		return
	}
	ticket := secureInput{secureInputSpec: spec, binding: binding, ID: id}
	result, err := s.nativeAction(r.Context(), &ticket, "models", "")
	if err != nil || len(result.Models) == 0 {
		httputil.WriteError(w, 503, "sign in to query available models")
		return
	}
	httputil.WriteJSON(w, 200, result.Models)
}
