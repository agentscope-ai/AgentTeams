package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestRequireAuthzDenyHook pins the P1-B controller half of the deny-audit
// design: RequireAuthz hands every denial to the injected hook (once, before
// the 403 is written) and never calls it for an allowed request.
func TestRequireAuthzDenyHook(t *testing.T) {
	t.Run("denied request calls the hook once", func(t *testing.T) {
		mw := newTestMiddleware(map[string]*CallerIdentity{
			"worker-token": {Role: RoleWorker, Username: "alice", WorkerName: "alice"},
		})
		type deniedCall struct {
			caller *CallerIdentity
			req    AuthzRequest
			err    error
		}
		var calls []deniedCall
		mw = mw.WithDenyHook(func(_ context.Context, caller *CallerIdentity, req AuthzRequest, err error) {
			calls = append(calls, deniedCall{caller: caller, req: req, err: err})
		})
		handler := mw.RequireAuthz(ActionCreate, "worker", nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("handler should not be called on denial")
		}))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workers", nil)
		req.Header.Set("Authorization", "Bearer worker-token")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d", w.Code)
		}
		if len(calls) != 1 {
			t.Fatalf("deny hook calls = %d, want 1", len(calls))
		}
		if calls[0].caller == nil || calls[0].caller.Username != "alice" {
			t.Fatalf("hook caller = %+v, want alice", calls[0].caller)
		}
		if calls[0].req.Action != ActionCreate || calls[0].req.ResourceKind != "worker" {
			t.Fatalf("hook req = %+v, want create/worker", calls[0].req)
		}
		if calls[0].err == nil {
			t.Fatal("hook err = nil, want the authorization error")
		}
	})

	t.Run("allowed request skips the hook", func(t *testing.T) {
		mw := newTestMiddleware(map[string]*CallerIdentity{
			"mgr-token": {Role: RoleManager, Username: "manager"},
		})
		calls := 0
		mw = mw.WithDenyHook(func(context.Context, *CallerIdentity, AuthzRequest, error) { calls++ })
		allowed := false
		handler := mw.RequireAuthz(ActionCreate, "worker", nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			allowed = true
		}))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workers", nil)
		req.Header.Set("Authorization", "Bearer mgr-token")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if !allowed {
			t.Fatal("manager should be allowed to create worker")
		}
		if calls != 0 {
			t.Fatalf("deny hook calls = %d, want 0", calls)
		}
	})

	t.Run("nil hook keeps the 403", func(t *testing.T) {
		mw := newTestMiddleware(map[string]*CallerIdentity{
			"worker-token": {Role: RoleWorker, Username: "alice", WorkerName: "alice"},
		})
		handler := mw.RequireAuthz(ActionCreate, "worker", nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workers", nil)
		req.Header.Set("Authorization", "Bearer worker-token")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("expected 403, got %d", w.Code)
		}
	})
}
