package gate

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGate(t *testing.T) {
	g := New()
	h := g.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/tasks", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("open = %d", rec.Code)
	}
	g.Set(true)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("closed = %d retry=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
	g.Set(false)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/tasks", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("reopened = %d", rec.Code)
	}
}
