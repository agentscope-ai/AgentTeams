package reme

import (
	"errors"
	"fmt"
	"net/http"
	stdproxy "net/http/httputil"
	"net/url"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

// Proxy is the manager-side reverse proxy in front of the per-agent ReMe
// processes. Workers (and the controller) talk to /internal/v1/reme/<agentID>/...
// and are transparently forwarded to the agent's loopback ReMe port with the
// per-agent REME_API_TOKEN injected. The proxy observes every request for
// idle-reclaim accounting.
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
// Mount under internalAuth (internal token) exactly like /internal/v1/mem/.
func (p *Proxy) Handler() http.Handler {
	return http.HandlerFunc(p.ServeHTTP)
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

	p.mgr.TouchActive(agentID)

	// Resolve the durable row for the port + token. A DB read per request is
	// acceptable at this stage (agents are bounded by MaxAgents); the hot
	// path is the forwarded request, not this lookup.
	cfg, err := p.mgr.store.Get(r.Context(), agentID)
	if errors.Is(err, ErrNotFound) {
		httputil.WriteError(w, http.StatusNotFound, httputil.CodeNotFound, "reme agent not provisioned")
		return
	}
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, httputil.CodeInternal, "reme agent lookup failed")
		return
	}

	// Fail closed unless the process is supervised here. The 11 frozen codes
	// have no 503-specific member; upstream_unavailable is the closest label
	// (the ReMe instance behind this proxy is the upstream).
	state, _, _ := p.mgr.GetProcessState(agentID)
	if state != "running" {
		httputil.WriteError(w, http.StatusServiceUnavailable, httputil.CodeUpstreamUnavailable,
			fmt.Sprintf("reme agent %s is not running (state=%s)", agentID, state))
		return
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
