package reme

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	stdproxy "net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

// Proxy is the manager-side reverse proxy in front of the per-agent ReMe
// processes. Workers (and internal tooling) talk to
// /internal/v1/reme/<agentID>/... and are transparently forwarded to the
// agent's loopback ReMe port with the per-agent REME_API_TOKEN injected. The
// proxy observes every request for idle-reclaim accounting.
//
// Auth on this face is the per-agent token, not the service internal token:
// the DSH reme-memory plugin (config `endpoint` + `authToken`) POSTs
// `${endpoint}/${job}` with `Authorization: Bearer <authToken>` and sends no
// internal-timestamp headers, so /internal/v1/reme/<agentID>/... accepts the
// agent's durable token as Bearer (or X-ReMe-API-Token) and compares it in
// constant time. The controller management routes (/internal/v1/reme/agents,
// /agents/{id}, /activate, /reclaim) stay behind the internal auth.
//
// ReMe processes bind 127.0.0.1 inside the service container only (ReMe's
// default host), so no per-agent port is reachable outside the service.
type Proxy struct {
	mgr *Manager
}

// NewProxy builds the proxy handler around a manager.
func NewProxy(mgr *Manager) *Proxy { return &Proxy{mgr: mgr} }

const prefix = "/internal/v1/reme/"

// Handler returns the http.Handler for the /internal/v1/reme/ subtree.
// Mount directly (NOT under internalAuth): the handler authenticates each
// request with the per-agent token (see Proxy doc).
func (p *Proxy) Handler() http.Handler {
	return http.HandlerFunc(p.ServeHTTP)
}

// authorized checks the caller's agent credential: X-ReMe-API-Token or
// `Authorization: Bearer <token>` (the DSH reme-memory plugin's form). Either
// matching the durable per-agent token authorizes; both are compared in
// constant time and an empty durable token never matches (fail closed).
func authorized(r *http.Request, want string) bool {
	if tok := strings.TrimSpace(r.Header.Get("X-ReMe-API-Token")); tok != "" && tokenMatches(want, tok) {
		return true
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return tokenMatches(want, strings.TrimSpace(auth[7:]))
	}
	return false
}

// tokenMatches compares the presented token with the durable per-agent one
// in constant time. An empty expected token never matches (fail closed).
func tokenMatches(want, got string) bool {
	if want == "" || got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(want), []byte(got)) == 1
}

// ServeHTTP dispatches /internal/v1/reme/<agentID>/<rest...> to the agent's
// ReMe instance.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, prefix)
	if path == "" {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest,
			"expected /internal/v1/reme/<agentID>/<path>")
		return
	}
	slash := strings.IndexByte(path, '/')
	var agentID, rest string
	if slash < 0 {
		agentID, rest = path, ""
	} else {
		agentID, rest = path[:slash], path[slash:] // keep leading slash
	}
	if _, err := SanitizeAgentID(agentID); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidRequest, "invalid agent id")
		return
	}

	// Resolve the durable row for the port + token. A DB read per request is
	// acceptable at this stage (agents are bounded by MaxAgents); the hot
	// path is the forwarded request, not this lookup. Unknown agent and bad
	// token are indistinguishable on this face (both 401): worker callers
	// only ever know their own agent id and token.
	cfg, err := p.mgr.store.Get(r.Context(), agentID)
	if errors.Is(err, ErrNotFound) {
		httputil.WriteError(w, http.StatusUnauthorized, httputil.CodeUnauthenticated, "reme agent token required")
		return
	}
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "reme agent lookup failed")
		return
	}
	if !authorized(r, cfg.APIToken) {
		httputil.WriteError(w, http.StatusUnauthorized, httputil.CodeUnauthenticated, "reme agent token required")
		return
	}
	p.mgr.TouchActive(agentID)

	// Lazy start (doc 10 §6): the idle sweep reclaims a worker's ReMe process
	// while its agent row stays, so the next authenticated request brings the
	// process back instead of failing the worker's memory call with 503.
	// Activate is idempotent and serialised per agent, so concurrent requests
	// spawn once; a degraded process stays fail-closed until an explicit
	// /activate. The spawn wait uses its own deadline: a disconnected client
	// must not abort the wake.
	state, _, _ := p.mgr.GetProcessState(agentID)
	if state != "running" {
		if state == "degraded" {
			httputil.WriteError(w, http.StatusServiceUnavailable, httputil.CodeUpstreamUnavailable,
				fmt.Sprintf("reme agent %s is degraded", agentID))
			return
		}
		actCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		activateErr := p.mgr.Activate(actCtx, agentID)
		cancel()
		if activateErr != nil {
			httputil.WriteError(w, http.StatusServiceUnavailable, httputil.CodeUpstreamUnavailable,
				fmt.Sprintf("reme agent %s is not running (wake failed: %v)", agentID, activateErr))
			return
		}
	}

	target, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", cfg.ReMePort))
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "reme proxy target invalid")
		return
	}
	rp := &stdproxy.ReverseProxy{
		Rewrite: func(pr *stdproxy.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = target.Host
			pr.Out.URL.Path = rest
			pr.Out.URL.RawQuery = r.URL.RawQuery
			// Strip any client-supplied ReMe token; inject the durable one.
			pr.Out.Header.Del("X-ReMe-API-Token")
			pr.Out.Header.Set("X-ReMe-API-Token", cfg.APIToken)
		},
	}
	rp.ServeHTTP(w, r)
}
