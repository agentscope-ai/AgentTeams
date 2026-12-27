package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestVersionEndpointReportsBuildVersion pins that /api/v1/version returns
// the version threaded through ServerDeps (stamped into main.version at
// build time) instead of the historical hardcoded "dev" (issue #1707).
func TestVersionEndpointReportsBuildVersion(t *testing.T) {
	h := NewStatusHandler(nil, "default", "embedded", "1.2.9-test")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
	rec := httptest.NewRecorder()

	h.Version(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, rec.Code, rec.Body.String())
	}
	var resp VersionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Controller != "1.2.9-test" {
		t.Fatalf("expected controller version %q, got %q", "1.2.9-test", resp.Controller)
	}
	if resp.KubeMode != "embedded" {
		t.Fatalf("expected kubeMode embedded, got %q", resp.KubeMode)
	}
}

// TestVersionEndpointFallbackDev pins the historical value for handlers built
// without an explicit version (test-rig ServerDeps leave deps.Version empty).
func TestVersionEndpointFallbackDev(t *testing.T) {
	h := NewStatusHandler(nil, "default", "incluster", "")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
	rec := httptest.NewRecorder()

	h.Version(rec, req)

	var resp VersionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Controller != "dev" {
		t.Fatalf("expected fallback controller version dev, got %q", resp.Controller)
	}
}

// TestClusterStatusUsesServiceCounts pins R3-2 P1: with a service source
// configured, /api/v1/status reads counts from the service, not CR Lists.
func TestClusterStatusUsesServiceCounts(t *testing.T) {
	var sawAuth, sawTimestamp, sawRequestID string
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/status/counts" {
			http.NotFound(w, r)
			return
		}
		sawAuth = r.Header.Get("Authorization")
		sawTimestamp = r.Header.Get("X-AT-Timestamp")
		sawRequestID = r.Header.Get("X-AT-Request-Id")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalWorkers":36,"totalTeams":7,"totalHumans":5}`))
	}))
	defer svc.Close()

	h := NewStatusHandler(nil, "default", "embedded", "test").WithServiceCounts(svc.URL, "internal-token")
	rec := httptest.NewRecorder()
	h.ClusterStatus(rec, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp ClusterStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.TotalWorkers != 36 || resp.TotalTeams != 7 || resp.TotalHumans != 5 {
		t.Fatalf("unexpected counts: %+v", resp)
	}
	if sawAuth != "Bearer internal-token" || sawTimestamp == "" || sawRequestID == "" {
		t.Fatalf("internal auth headers missing: auth=%q ts=%q req=%q", sawAuth, sawTimestamp, sawRequestID)
	}
}

// TestClusterStatusServiceCountsFailureIs503 pins fail-closed: a
// configured-but-failing service counts call must not fall back to CRs.
func TestClusterStatusServiceCountsFailureIs503(t *testing.T) {
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer svc.Close()
	h := NewStatusHandler(nil, "default", "embedded", "test").WithServiceCounts(svc.URL, "token")
	rec := httptest.NewRecorder()
	h.ClusterStatus(rec, httptest.NewRequest(http.MethodGet, "/api/v1/status", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestReadyzUsesInjectedCheck pins /readyz: 503 with reason when the
// predicate reports not-ready, 200 when ready, 200 by default.
func TestReadyzUsesInjectedCheck(t *testing.T) {
	h := NewStatusHandler(nil, "default", "embedded", "test")
	rec := httptest.NewRecorder()
	h.Readyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("default ready: status=%d", rec.Code)
	}

	h.WithReadyCheck(func() (bool, string) { return false, "controller client not built" })
	rec = httptest.NewRecorder()
	h.Readyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "controller client not built") {
		t.Fatalf("not-ready: status=%d body=%s", rec.Code, rec.Body.String())
	}

	h.WithReadyCheck(func() (bool, string) { return true, "" })
	rec = httptest.NewRecorder()
	h.Readyz(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("ready: status=%d", rec.Code)
	}
}
