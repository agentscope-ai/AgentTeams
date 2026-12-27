package server

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	athttputil "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

// newServiceResourceProxy forwards a public resource request (already
// authenticated/authorized by the controller middleware) to the service
// API. The caller's bearer token is preserved so the service can run its own
// token review. An empty or malformed service URL fails closed.
// newHumanReadProxy forwards Human reads to the service while carrying the
// controller's deployment capability that is not stored in res.humans.
func newHumanReadProxy(rawBase string, passwordResetEnabled func() bool) http.Handler {
	inner := newServiceResourceProxy(rawBase)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if passwordResetEnabled != nil && passwordResetEnabled() {
			r.Header.Set("X-AT-Password-Reset-Enabled", "true")
		} else {
			r.Header.Del("X-AT-Password-Reset-Enabled")
		}
		inner.ServeHTTP(w, r)
	})
}

func newServiceResourceProxy(rawBase string) http.Handler {
	base := strings.TrimSpace(rawBase)
	if base == "" {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			athttputil.WriteError(w, http.StatusServiceUnavailable, "service URL is not configured")
		})
	}
	target, err := url.Parse(base)
	if err != nil || target.Scheme == "" || target.Host == "" {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			athttputil.WriteError(w, http.StatusServiceUnavailable, "service URL is invalid")
		})
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		athttputil.WriteError(w, http.StatusBadGateway, "service resource API unavailable")
	}
	return proxy
}
