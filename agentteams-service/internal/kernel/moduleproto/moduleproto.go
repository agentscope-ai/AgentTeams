// Package moduleproto is the module-side half of the kernel module contract:
// the internal-token gate and health/ready handlers over the UDS-only HTTP
// protocol. Modules must not serve any request that did not come from the
// kernel (socket permissions + this token are the two gates).
package moduleproto

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
)

// RequireInternalToken rejects requests whose X-Atf-Internal-Token does not
// match the per-boot token injected by the kernel. An empty server token is a
// configuration error and fails closed.
func RequireInternalToken(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-Atf-Internal-Token")
		if token == "" || got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"unauthenticated","message":"kernel internal token required"}}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Health returns /healthz (process alive) and /readyz (ready func) handlers.
func Health(ready func(r *http.Request) error) (health, readyz http.HandlerFunc) {
	health = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}
	readyz = func(w http.ResponseWriter, r *http.Request) {
		if ready != nil {
			if err := ready(r); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]string{"status": "not_ready", "error": err.Error()})
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	}
	return health, readyz
}
