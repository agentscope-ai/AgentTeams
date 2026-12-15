package server

import (
	"net/http"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/metrics"
)

func withControllerHTTPMetrics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, statusCode: http.StatusOK}
		start := time.Now()
		rec.serve(next, r)
		metrics.ObserveControllerHTTP(r.Method, routePattern(r), start, rec.statusCode)
	})
}

func routePattern(r *http.Request) string {
	pattern := r.Pattern
	if pattern == "" {
		return "unmatched"
	}
	prefix := r.Method + " "
	if strings.HasPrefix(pattern, prefix) {
		return strings.TrimPrefix(pattern, prefix)
	}
	return pattern
}

type statusRecorder struct {
	http.ResponseWriter
	statusCode int
	committed  bool
}

func (r *statusRecorder) serve(next http.Handler, req *http.Request) {
	defer recoverHandlerPanic(r, req)
	next.ServeHTTP(r, req)
}

func (r *statusRecorder) WriteHeader(statusCode int) {
	r.ResponseWriter.WriteHeader(statusCode)
	if !r.committed && (statusCode >= 200 || statusCode == http.StatusSwitchingProtocols) {
		r.committed = true
		r.statusCode = statusCode
	}
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	r.committed = true
	return r.ResponseWriter.Write(p)
}

func (r *statusRecorder) FlushError() error {
	r.committed = true
	return http.NewResponseController(r.ResponseWriter).Flush()
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}
