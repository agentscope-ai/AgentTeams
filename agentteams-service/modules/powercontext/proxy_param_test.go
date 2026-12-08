package powercontext

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

type fakeScopes map[string]string

func (f fakeScopes) Exists(_ context.Context, scopeID string) (bool, error) {
	_, ok := f[scopeID]
	return ok, nil
}

func (f fakeScopes) ScopeForString(_ context.Context, anchorType, anchorID string) (string, error) {
	if s, ok := f[anchorType+":"+anchorID]; ok {
		return s, nil
	}
	return "", errors.New("not found")
}

func newParamSocket(t *testing.T) (string, *string) {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "pc-param.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var gotPath string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"ok\":true,\"bodyBytes\":" + itoa(len(raw)) + "}"))
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { _ = srv.Close() })
	return socket, &gotPath
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}

func TestProxyPathParams(t *testing.T) {
	socket, gotPath := newParamSocket(t)
	guards := fakeScopes{"scp_a": "scp_a", "human:h1": "scp_a", "project:p9": "scp_p"}
	p := &Proxy{Socket: socket, ScopeGuard: guards}

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/mem/scopes/scp_a", nil)
	rec := httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || *gotPath != "/v1/scopes/scp_a" {
		t.Fatalf("scope get = %d path=%q", rec.Code, *gotPath)
	}

	req = httptest.NewRequest(http.MethodPost, "/internal/v1/mem/scopes/scp_a/artifacts", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || *gotPath != "/v1/scopes/scp_a/artifacts" {
		t.Fatalf("artifacts = %d path=%q", rec.Code, *gotPath)
	}

	// Path scope that is not anchored must be rejected before upstream.
	req = httptest.NewRequest(http.MethodGet, "/internal/v1/mem/scopes/scp_unknown", nil)
	rec = httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unanchored path scope = %d", rec.Code)
	}

	// Actor guard compares the path scope, not a body scope.
	p.RequireActor = true
	req = httptest.NewRequest(http.MethodGet, "/internal/v1/mem/scopes/scp_p", nil)
	req.Header.Set("X-AT-Actor-Type", "human")
	req.Header.Set("X-AT-Actor-ID", "h1")
	rec = httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("actor path mismatch = %d", rec.Code)
	}

	// Unknown nested shape stays 404 (no prefix catch-all).
	req = httptest.NewRequest(http.MethodGet, "/internal/v1/mem/scopes/a/b/c/d/e", nil)
	rec = httptest.NewRecorder()
	p.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown route = %d", rec.Code)
	}
}
