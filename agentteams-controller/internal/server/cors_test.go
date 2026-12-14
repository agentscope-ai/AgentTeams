package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCORSDisabledByDefault(t *testing.T) {
	called := false
	h := withCORS(nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p/rooms", nil)
	req.Header.Set("Origin", "https://workbench.example")
	h.ServeHTTP(rec, req)
	if !called || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("CORS must be a no-op when no origins are configured")
	}
}

func TestCORSAllowsConfiguredOriginAndPreflight(t *testing.T) {
	called := false
	h := withCORS(corsAllowedOrigins(" https://a.example, https://b.example "), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.Header().Set("ETag", "abc")
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p/rooms", nil)
	req.Header.Set("Origin", "https://a.example")
	h.ServeHTTP(rec, req)
	if !called {
		t.Fatal("allowed origin must reach the handler")
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://a.example" {
		t.Fatalf("Access-Control-Allow-Origin = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Expose-Headers"); got == "" {
		t.Fatal("expose headers must be set for allowed origins")
	}

	pre := httptest.NewRecorder()
	preq := httptest.NewRequest(http.MethodOptions, "/api/v1/projects/p/rooms", nil)
	preq.Header.Set("Origin", "https://b.example")
	preq.Header.Set("Access-Control-Request-Method", "PUT")
	preq.Header.Set("Access-Control-Request-Headers", "authorization, content-type")
	h.ServeHTTP(pre, preq)
	if pre.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d", pre.Code)
	}
	if got := pre.Header().Get("Access-Control-Allow-Methods"); got == "" {
		t.Fatal("preflight must advertise allowed methods")
	}
	if got := pre.Header().Get("Access-Control-Allow-Headers"); got != "authorization, content-type" {
		t.Fatalf("preflight allowed headers = %q", got)
	}
}

func TestCORSRejectsUnknownOrigin(t *testing.T) {
	h := withCORS(corsAllowedOrigins("https://a.example"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/api/v1/projects/p/rooms", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Method", "PUT")
	h.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("unknown origin must not receive CORS headers")
	}
}
