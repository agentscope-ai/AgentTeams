package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestServiceResourceProxyForwardsManagerRequest(t *testing.T) {
	var got struct {
		method, path, auth string
	}
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path, got.auth = r.Method, r.URL.RequestURI(), r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer service.Close()

	proxy := newServiceResourceProxy(service.URL)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/managers?dry=1", strings.NewReader(`{"name":"default"}`))
	req.Header.Set("Authorization", "Bearer user-token")
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || got.method != http.MethodPost ||
		got.path != "/api/v1/managers?dry=1" || got.auth != "Bearer user-token" {
		t.Fatalf("proxy = %d got=%+v body=%s", rec.Code, got, rec.Body.String())
	}
}

func TestServiceResourceProxyFailsClosedWithoutURL(t *testing.T) {
	for _, raw := range []string{"", "not-a-url"} {
		proxy := newServiceResourceProxy(raw)
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/managers", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("url %q status = %d, want 503", raw, rec.Code)
		}
	}
}
