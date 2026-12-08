package resources

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// forwardProxy is the shared transparent-write transport for teams and
// humans: stream the inbound body (1 MiB cap) to the controller, buffer the
// bounded response, and never rewrite its bytes.
func forwardProxy(w http.ResponseWriter, r *http.Request, controllerURL string, client *http.Client, lg *slog.Logger) (*upstreamResponse, bool) {
	if controllerURL == "" {
		writeUpstreamUnavailable(w, "controller unavailable")
		return nil, false
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	}
	target := strings.TrimRight(controllerURL, "/") + r.URL.RequestURI()
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
	if err != nil {
		lg.Error("proxy: build controller request", "err", err, "request_id", requestID(r))
		writeUpstreamUnavailable(w, "controller unavailable")
		return nil, false
	}
	if r.ContentLength >= 0 {
		req.ContentLength = r.ContentLength
	}
	for _, h := range proxyRequestHeaders {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	if id := requestID(r); id != "" {
		req.Header.Set(proxyRequestIDHeader, id)
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		lg.Warn("proxy: controller request failed", "err", err, "request_id", requestID(r))
		writeUpstreamUnavailable(w, "controller unavailable")
		return nil, false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, proxyMaxResponseBytes+1))
	if err != nil {
		lg.Warn("proxy: read controller response", "err", err, "request_id", requestID(r))
		writeUpstreamUnavailable(w, "controller unavailable")
		return nil, false
	}
	if len(body) > proxyMaxResponseBytes {
		writeUpstreamUnavailable(w, "controller response too large")
		return nil, false
	}
	return &upstreamResponse{status: resp.StatusCode, header: resp.Header.Clone(), body: body}, true
}
