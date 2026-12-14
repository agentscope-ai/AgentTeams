// Package gate provides the kernel's module-update freeze switch: while a
// module activation is running, module routes answer 503 instead of racing
// the version switch (55 §5). The self-update endpoints are mounted outside
// the gate so the orchestrator itself can still run.
package gate

import (
	"net/http"
	"sync/atomic"
)

// Gate is an atomic stop-write flag.
type Gate struct{ stopped atomic.Bool }

// New returns an open gate.
func New() *Gate { return &Gate{} }

// Set opens or closes the gate.
func (g *Gate) Set(stop bool) { g.stopped.Store(stop) }

// Stopped reports the current state.
func (g *Gate) Stopped() bool { return g.stopped.Load() }

// Middleware serves 503 with Retry-After while the gate is closed.
func (g *Gate) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.Stopped() {
			w.Header().Set("Retry-After", "10")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"module_updating","message":"module update in progress; retry shortly"}}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}
