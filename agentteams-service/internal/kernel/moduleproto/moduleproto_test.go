package moduleproto

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequireInternalToken(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := RequireInternalToken("boot-token", ok)
	for _, tc := range []struct {
		token string
		want  int
	}{{"", http.StatusUnauthorized}, {"wrong", http.StatusUnauthorized}, {"boot-token", http.StatusOK}} {
		req := httptest.NewRequest(http.MethodGet, "/internal/v1/tasks", nil)
		if tc.token != "" {
			req.Header.Set("X-Atf-Internal-Token", tc.token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("token %q = %d, want %d", tc.token, rec.Code, tc.want)
		}
	}
	// an empty server token fails closed even with a matching empty header
	rec := httptest.NewRecorder()
	RequireInternalToken("", ok).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("empty server token = %d", rec.Code)
	}
}

func TestHealthHandlers(t *testing.T) {
	h, r := Health(func(*http.Request) error { return nil })
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("health = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	r(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("ready = %d", rec.Code)
	}
}
