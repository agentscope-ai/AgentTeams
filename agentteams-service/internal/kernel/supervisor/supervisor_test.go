package supervisor

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestHelperModuleProcess is the child side of the supervisor tests: it
// serves the UDS-only module protocol used by every module.
func TestHelperModuleProcess(t *testing.T) {
	socket := os.Getenv("SUP_HELPER_SOCKET")
	if socket == "" {
		t.Skip("helper process only")
	}
	_ = os.Remove(socket)
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(socket, 0o600)
	mux := http.NewServeMux()
	exited := int32(0)
	crashAfterReady := os.Getenv("SUP_HELPER_CRASH_AFTER_READY") != ""
	unready := os.Getenv("SUP_HELPER_UNREADY") != ""
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if unready {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		if crashAfterReady && atomic.CompareAndSwapInt32(&exited, 0, 1) {
			go func() { time.Sleep(300 * time.Millisecond); os.Exit(1) }()
		}
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"method": r.Method, "path": r.URL.Path, "headers": r.Header})
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	<-sig
	_ = srv.Close()
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func startHelper(t *testing.T, socket string, extraEnv ...string) *Supervisor {
	t.Helper()
	sup := New(testLogger())
	spec := Spec{
		ID: "echo", SocketPath: socket,
		Command:      []string{os.Args[0], "-test.run=TestHelperModuleProcess", "--"},
		Env:          append([]string{"SUP_HELPER_SOCKET=" + socket}, extraEnv...),
		ReadyTimeout: 10 * time.Second, StopTimeout: 5 * time.Second, MaxRestarts: 3,
		BackoffBase: 100 * time.Millisecond, BackoffCap: time.Second,
	}
	if err := sup.Start(context.Background(), spec); err != nil {
		sup.Shutdown()
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { sup.Shutdown() })
	return sup
}

func TestSupervisorLifecycleAndProxy(t *testing.T) {
	socket := filepath.Join(shortTempDir(t), "echo.sock")
	sup := startHelper(t, socket)
	st, ok := sup.Status("echo")
	if !ok || st.State != StateHealthy || st.PID == 0 {
		t.Fatalf("status = %+v", st)
	}
	if !sup.Healthy() {
		t.Fatal("aggregate health false")
	}
	proxy := sup.Proxy("echo", func(req *http.Request) {
		req.Header.Set("X-Atf-Actor", "kernel-verified")
		req.Header.Set("X-Atf-Actor-Type", "human")
		req.Header.Set("X-Atf-Internal-Token", "boot-token")
	})
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/echo", nil)
	req.Header.Set("X-Atf-Actor", "evil")
	req.Header.Set("Authorization", "Bearer evil")
	req.Header.Set("Cookie", "sid=evil")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct{ Headers map[string][]string }
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if got := body.Headers["X-Atf-Actor"]; len(got) != 1 || got[0] != "kernel-verified" {
		t.Fatalf("actor headers = %v", got)
	}
	if len(body.Headers["Authorization"]) != 0 || len(body.Headers["Cookie"]) != 0 {
		t.Fatalf("auth headers leaked: %+v", body.Headers)
	}
	if got := body.Headers["X-Atf-Internal-Token"]; len(got) != 1 || got[0] != "boot-token" {
		t.Fatalf("internal token = %v", got)
	}
	if err := sup.Stop("echo"); err != nil {
		t.Fatal(err)
	}
	if st, _ := sup.Status("echo"); st.State != StateStopped {
		t.Fatalf("stopped state = %s", st.State)
	}
}

func TestSupervisorCrashRestart(t *testing.T) {
	socket := filepath.Join(shortTempDir(t), "crash.sock")
	sup := startHelper(t, socket, "SUP_HELPER_CRASH_AFTER_READY=1")
	deadline := time.Now().Add(8 * time.Second)
	for {
		st, _ := sup.Status("echo")
		if st.Restarts >= 1 && st.State == StateHealthy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no restart observed: %+v", st)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestSupervisorReadyFailure(t *testing.T) {
	socket := filepath.Join(shortTempDir(t), "unready.sock")
	sup := New(testLogger())
	spec := Spec{ID: "echo", SocketPath: socket, Command: []string{os.Args[0], "-test.run=TestHelperModuleProcess", "--"},
		Env: []string{"SUP_HELPER_SOCKET=" + socket, "SUP_HELPER_UNREADY=1"}, ReadyTimeout: 2 * time.Second, StopTimeout: 2 * time.Second}
	if err := sup.Start(context.Background(), spec); err == nil {
		_ = sup.Stop("echo")
		t.Fatal("unready module started")
	}
	if st, _ := sup.Status("echo"); st.State != StateFailed {
		t.Fatalf("state = %s", st.State)
	}
}

func TestSupervisorRestartLimit(t *testing.T) {
	socket := filepath.Join(shortTempDir(t), "loop.sock")
	sup := startHelper(t, socket, "SUP_HELPER_CRASH_AFTER_READY=1")
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, _ := sup.Status("echo")
		if st.State == StateFailed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no failed state: %+v", st)
		}
		time.Sleep(150 * time.Millisecond)
	}
}
