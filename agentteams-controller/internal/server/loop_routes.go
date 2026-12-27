package server

// Loop control-plane route ownership (R3-1).
//
// The loop control plane has no CRD authority any more: loops live in the
// task service (work.loops) and every loop route forwards to the service's
// /internal/v1/loops* face through the signed-claims TaskForge gateway. The
// route family is therefore owned by the gateway whenever one is configured,
// independent of TaskForgeRoutesCutover: that flag only moves the legacy
// project/task business routes (see route_ownership.go), and coupling loop
// control to it would leave pause/resume on a retired CR path while the
// gateway is already available. With no gateway configured the routes stay
// registered but fail closed with 503 — the controller no longer falls back
// to reading or writing Loop CRs.

import (
	"net/http"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

// loopRouteSpec is one public loop control-plane route and the authorization
// decision the controller middleware applies before the gateway forwards it.
// The service re-checks project/team ACL with the caller's claims.
type loopRouteSpec struct {
	Pattern string
	Action  authpkg.Action
	Kind    string
	NameFn  authpkg.ResourceNameFunc
}

// loopRouteSpecs is the single source of truth for the loop route family:
// registerTaskForgeGateway mounts it on the gateway and
// registerLoopServiceFallback mounts the same patterns on the fail-closed
// handler, so the two owners can never drift apart (or both register the
// same pattern and panic the mux).
func loopRouteSpecs(nameFn authpkg.ResourceNameFunc) []loopRouteSpec {
	return []loopRouteSpec{
		// Reads + writes of the loop row (work.loops).
		{Pattern: "GET /api/v1/loops", Action: authpkg.ActionList, Kind: "loop"},
		{Pattern: "GET /api/v1/loops/{name}", Action: authpkg.ActionGet, Kind: "loop", NameFn: nameFn},
		{Pattern: "POST /api/v1/loops", Action: authpkg.ActionCreate, Kind: "loop"},
		{Pattern: "POST /api/v1/loops/{name}/pause", Action: authpkg.ActionUpdate, Kind: "loop", NameFn: nameFn},
		{Pattern: "POST /api/v1/loops/{name}/resume", Action: authpkg.ActionUpdate, Kind: "loop", NameFn: nameFn},
		{Pattern: "POST /api/v1/loops/{name}/trigger", Action: authpkg.ActionUpdate, Kind: "loop", NameFn: nameFn},
		// Occurrence / iteration read faces of the same loop row.
		{Pattern: "GET /api/v1/loops/{name}/occurrences", Action: authpkg.ActionList, Kind: "loop", NameFn: nameFn},
		{Pattern: "POST /api/v1/loops/{name}/occurrences/{oid}/status", Action: authpkg.ActionUpdate, Kind: "loop", NameFn: nameFn},
		{Pattern: "GET /api/v1/loops/{name}/iterations", Action: authpkg.ActionList, Kind: "loop", NameFn: nameFn},
		{Pattern: "GET /api/v1/occurrences/{oid}", Action: authpkg.ActionGet, Kind: "loop"},
	}
}

// registerLoopServiceFallback registers the loop route family when no
// TaskForge gateway is configured. Every authenticated call answers 503: the
// service is the only authority for loops, and the controller deliberately
// has no CRD fallback for them. Keeping the patterns registered preserves the
// unified route-ownership invariant (a family always has exactly one owner,
// never a 404/405 gap) and gives callers an actionable error instead of an
// opaque not-found.
func registerLoopServiceFallback(mux *http.ServeMux, mw *authpkg.Middleware) {
	nameFn := func(r *http.Request) string { return r.PathValue("name") }
	unavailable := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httputil.WriteError(w, http.StatusServiceUnavailable,
			"loop control requires the task service gateway (configure AGENTTEAMS_TASKFORGE_URL and the claims secret); the controller no longer serves loops from CRDs")
	})
	for _, rt := range loopRouteSpecs(nameFn) {
		mux.Handle(rt.Pattern, mw.RequireAuthz(rt.Action, rt.Kind, rt.NameFn)(unavailable))
	}
}
