package supervisor

// Per-route module proxy timeouts (MFGraph 1 GiB upload path).
//
// The kernel HTTP server keeps process-wide ReadTimeout/WriteTimeout (30 s /
// 60 s) for ordinary control calls. A module upload route can opt into a
// longer bound with ProxyLimits.RouteTimeout; ProxyWithLimits then extends the
// read/write deadlines of that one request through http.ResponseController.
// These tests run the proxy behind a real http.Server with tiny server
// timeouts so both directions (slow request body, slow module response) fail
// without the route timeout and pass with it.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestTimeoutHelperModule is the fake module process used by the timeout
// tests. It is spawned with -test.run=TestTimeoutHelperModule.
func TestTimeoutHelperModule(t *testing.T) {
	socket := os.Getenv("SUP_TIMEOUT_SOCKET")
	if socket == "" {
		t.Skip("helper process only")
	}
	_ = os.Remove(socket)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(socket, 0o600)
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/slow-body", func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]int64{"bytes": n})
	})
	mux.HandleFunc("/slow-response", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(900 * time.Millisecond)
		_, _ = w.Write([]byte("late but fine"))
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	<-sig
	_ = srv.Close()
}

func startTimeoutHelper(t *testing.T) *Supervisor {
	t.Helper()
	dir, err := os.MkdirTemp("", "suptimeout")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "module.sock")
	sup := New(testLogger())
	spec := Spec{
		ID: "slowmod", SocketPath: socket,
		Command:      []string{os.Args[0], "-test.run=TestTimeoutHelperModule", "--"},
		Env:          []string{"SUP_TIMEOUT_SOCKET=" + socket},
		ReadyTimeout: 10 * time.Second, StopTimeout: 5 * time.Second, MaxRestarts: 3,
		BackoffBase: 50 * time.Millisecond, BackoffCap: time.Second,
	}
	if err := sup.Start(context.Background(), spec); err != nil {
		sup.Shutdown()
		t.Fatalf("start helper: %v", err)
	}
	t.Cleanup(sup.Shutdown)
	return sup
}

// pacedReader is a chunked request body that takes pauses between reads, so a
// request with the server's default ReadTimeout is aborted mid-body.
type pacedReader struct {
	chunk     []byte
	remaining int
	pause     time.Duration
}

func (r *pacedReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.chunk)
	r.remaining--
	time.Sleep(r.pause)
	return n, nil
}

// withServerTimeouts starts an httptest server for h with tiny process-wide
// server timeouts, the condition the real kernel server's defaults impose on
// long module proxy requests.
func withServerTimeouts(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ReadTimeout = 300 * time.Millisecond
	srv.Config.WriteTimeout = 300 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func doPacedBody(t *testing.T, srv *httptest.Server, path string) (int, error) {
	t.Helper()
	body := &pacedReader{chunk: bytes.Repeat([]byte("x"), 16<<10), remaining: 12, pause: 100 * time.Millisecond}
	req, err := http.NewRequest(http.MethodPost, srv.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func doSlowResponse(t *testing.T, srv *httptest.Server) (int, string, error) {
	t.Helper()
	resp, err := http.Post(srv.URL+"/slow-response", "application/octet-stream", bytes.NewReader([]byte("tiny")))
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), nil
}

// TestProxyRouteTimeoutExtendsReadDeadline: a request body paced over 1.2 s
// exceeds the 300 ms server ReadTimeout; only the route with an explicit
// timeout survives.
func TestProxyRouteTimeoutExtendsReadDeadline(t *testing.T) {
	sup := startTimeoutHelper(t)
	limited := sup.ProxyWithLimits("slowmod", nil, ProxyLimits{
		RouteTimeout: map[string]time.Duration{"/slow-body": 2 * time.Second},
	})
	srv := withServerTimeouts(t, limited)
	if code, err := doPacedBody(t, srv, "/slow-body"); err != nil || code != http.StatusCreated {
		t.Fatalf("route timeout: slow body = %d err=%v, want 201", code, err)
	}

	// The same proxy without an explicit route timeout keeps the server
	// default and aborts the request: the default behavior is unchanged.
	plain := sup.ProxyWithLimits("slowmod", nil, ProxyLimits{})
	plainSrv := withServerTimeouts(t, plain)
	if code, err := doPacedBody(t, plainSrv, "/slow-body"); err == nil && code == http.StatusCreated {
		t.Fatalf("default limits: slow body unexpectedly succeeded (code=%d)", code)
	}
}

// TestProxyRouteTimeoutExtendsWriteDeadline: the module answers after 900 ms,
// beyond the 300 ms server WriteTimeout; the explicit route timeout extends the
// write deadline and the module-wide Timeout does too.
func TestProxyRouteTimeoutExtendsWriteDeadline(t *testing.T) {
	sup := startTimeoutHelper(t)
	for _, tc := range []struct {
		name   string
		limits ProxyLimits
	}{
		{"route timeout", ProxyLimits{RouteTimeout: map[string]time.Duration{"/slow-response": 2 * time.Second}}},
		{"module timeout", ProxyLimits{Timeout: 2 * time.Second}},
	} {
		srv := withServerTimeouts(t, sup.ProxyWithLimits("slowmod", nil, tc.limits))
		code, body, err := doSlowResponse(t, srv)
		if err != nil || code != http.StatusOK || body != "late but fine" {
			t.Fatalf("%s: slow response = %d %q err=%v, want 200", tc.name, code, body, err)
		}
	}

	// Without an explicit timeout the process-wide WriteTimeout still bounds
	// the request: the default behavior is unchanged.
	srv := withServerTimeouts(t, sup.ProxyWithLimits("slowmod", nil, ProxyLimits{}))
	if code, _, err := doSlowResponse(t, srv); err == nil && code == http.StatusOK {
		t.Fatalf("default limits: slow response unexpectedly succeed (code=%d)", code)
	}
}
