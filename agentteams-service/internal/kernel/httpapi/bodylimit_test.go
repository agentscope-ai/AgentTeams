package httpapi

// Tests for the process-wide request body guard and for the ResponseController
// pass-through used by module proxy routes with an explicit timeout.

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const twoMiB = 2 << 20

func readAllHandler(w http.ResponseWriter, r *http.Request) {
	n, err := io.Copy(io.Discard, r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if n != twoMiB {
		http.Error(w, "short read", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// TestBodyLimitExemptionOnlyForConfiguredRoutes: a route with an explicit
// module proxy body cap may exceed the process-wide 1 MiB guard; every other
// route keeps the default guard.
func TestBodyLimitExemptionOnlyForConfiguredRoutes(t *testing.T) {
	srv := New(nil)
	srv.MountFunc("PUT /internal/v1/mfgraph/objects/{ws}", readAllHandler)
	srv.MountFunc("PUT /internal/v1/plain", readAllHandler)
	srv.SetBodyLimitExempt(func(r *http.Request) bool {
		return strings.HasPrefix(r.URL.Path, "/internal/v1/mfgraph/objects/")
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	payload := bytes.Repeat([]byte("x"), twoMiB)
	upload := func(path string) int {
		req, err := http.NewRequest(http.MethodPut, ts.URL+path, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Logf("%s: request error (body guard closed the body): %v", path, err)
			return 0
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	if code := upload("/internal/v1/mfgraph/objects/ws1"); code != http.StatusCreated {
		t.Fatalf("exempt route status = %d, want 201 (2 MiB must reach the proxy)", code)
	}
	if code := upload("/internal/v1/plain"); code != http.StatusBadRequest && code != 0 {
		t.Fatalf("plain route status = %d, want 400/default-guard rejection", code)
	}
}

// TestStatusRecorderUnwrapReachesConnection: the access-log recorder must not
// hide the connection from http.ResponseController, otherwise a module proxy
// route with an explicit timeout could not extend its deadlines.
func TestStatusRecorderUnwrapReachesConnection(t *testing.T) {
	srv := New(nil)
	var rcErr error
	srv.MountFunc("GET /deadline", func(w http.ResponseWriter, _ *http.Request) {
		rcErr = http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Minute))
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	resp, err := http.Get(ts.URL + "/deadline")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if rcErr != nil {
		t.Fatalf("SetReadDeadline through access-log recorder: %v (statusRecorder must implement Unwrap)", rcErr)
	}
}
