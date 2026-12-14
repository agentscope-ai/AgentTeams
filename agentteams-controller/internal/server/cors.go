package server

import (
	"net/http"
	"strings"
)

// corsAllowedOrigins reads the browser origins allowed to call the public API.
// An empty list disables CORS entirely (same-origin clients and native apps do
// not need it); "*" is accepted for deployments that intentionally expose the
// API to every origin. Native mobile clients do not perform preflight, so
// enabling this only widens the browser surface.
func corsAllowedOrigins(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func corsOriginAllowed(allowed []string, origin string) bool {
	if origin == "" {
		return false
	}
	for _, candidate := range allowed {
		if candidate == "*" || candidate == origin {
			return true
		}
	}
	return false
}

// withCORS answers browser preflight requests and exposes the headers a
// cross-origin workbench or mobile web build needs. The request still goes
// through the normal authentication middleware; CORS never bypasses auth.
func withCORS(allowed []string, next http.Handler) http.Handler {
	if len(allowed) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if !corsOriginAllowed(allowed, origin) {
			next.ServeHTTP(w, r)
			return
		}
		head := w.Header()
		head.Set("Access-Control-Allow-Origin", origin)
		head.Add("Vary", "Origin")
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			head.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			requested := strings.TrimSpace(r.Header.Get("Access-Control-Request-Headers"))
			if requested == "" {
				requested = "Authorization, Content-Type, If-Match, If-None-Match, X-Request-Id"
			}
			head.Set("Access-Control-Allow-Headers", requested)
			head.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		head.Set("Access-Control-Expose-Headers", "ETag, X-Workflow-Source, X-Request-Id, Location")
		next.ServeHTTP(w, r)
	})
}
