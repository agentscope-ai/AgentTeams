package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestWithPanicRecoveryReturns500AndSurvives pins P1-4: a handler panic
// must become a 500 response instead of escaping to the connection
// goroutine (which would kill the whole controller process: REST API,
// every reconciler, and the embedded kine endpoint).
func TestWithPanicRecoveryReturns500AndSurvives(t *testing.T) {
	panicking := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("handler exploded")
	})
	h := withPanicRecovery(panicking)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/boom", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%q, want 500 after a handler panic", rec.Code, rec.Body.String())
	}

	// A healthy handler served through the same wrapper kind still works.
	fine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	rec2 := httptest.NewRecorder()
	withPanicRecovery(fine).ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/v1/fine", nil))
	if rec2.Code != http.StatusNoContent {
		t.Fatalf("status=%d, want 204 for the healthy handler", rec2.Code)
	}
}

// TestWithPanicRecoveryPassesThroughUnchanged pins that a handler which
// does not panic is served unchanged (status, headers and body).
func TestWithPanicRecoveryPassesThroughUnchanged(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("passthrough-body"))
	})
	rec := httptest.NewRecorder()
	withPanicRecovery(inner).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "passthrough-body" {
		t.Fatalf("passthrough altered the response: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type=%q, want application/json untouched", ct)
	}
}
