package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWithPanicRecoveryReturns500AndSurvives(t *testing.T) {
	panicking := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("handler exploded")
	})
	h := withControllerHTTPMetrics(panicking)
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
	withControllerHTTPMetrics(fine).ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/api/v1/fine", nil))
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
	withControllerHTTPMetrics(inner).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "passthrough-body" {
		t.Fatalf("passthrough altered the response: status=%d body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type=%q, want application/json untouched", ct)
	}
}

func TestPanicAfterResponseStartedAbortsTransfer(t *testing.T) {
	for _, mode := range []string{"body", "flush", "header"} {
		t.Run(mode, func(t *testing.T) {
			s := httptest.NewServer(withControllerHTTPMetrics(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "body":
					_, _ = io.WriteString(w, "original")
				case "header":
					w.WriteHeader(http.StatusOK)
					panic("after header")
				}
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Error(err)
				}
				panic("after flush")
			})))
			defer s.Close()
			res, err := s.Client().Get(s.URL)
			if mode == "header" && err != nil {
				return // net/http can discard buffered headers on abort.
			}
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != io.ErrUnexpectedEOF || (mode == "body" && string(body) != "original") || (mode != "body" && len(body) != 0) {
				t.Fatalf("expected interrupted response without appended text, got %q, %v", body, err)
			}
		})
	}
}

func TestControllerTransferTimeouts(t *testing.T) {
	srv, _ := etagRouteServer(t)
	cfg := srv.server
	if cfg.ReadHeaderTimeout <= 0 || cfg.IdleTimeout <= 0 || cfg.ReadTimeout != 0 || cfg.WriteTimeout != 0 {
		t.Fatal("bound headers and idle connections without capping transfers or provisioning")
	}
}

func TestIntentionalAbortIsPreserved(t *testing.T) {
	defer func() {
		if recover() != http.ErrAbortHandler {
			t.Fatal("expected net/http to handle the abort")
		}
	}()
	withControllerHTTPMetrics(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
}
