package mfgraph

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// startReadyServer serves handler on a temporary UDS and returns its path.
func startReadyServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mfready")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "m.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return socket
}

func readyBody(body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})
}

func newTestMonitor(t *testing.T, socket string, buf *bytes.Buffer) *Monitor {
	t.Helper()
	return &Monitor{
		Socket: socket,
		Log:    slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
}

// TestMonitorReadyAndOutboxOK parses a healthy /readyz body.
func TestMonitorReadyAndOutboxOK(t *testing.T) {
	socket := startReadyServer(t, readyBody(`{"status":"ready","version":"0.1.0","checks":{"db":"ok","storage":"ok","outbox":"ok"}}`))
	var buf bytes.Buffer
	m := newTestMonitor(t, socket, &buf)
	if err := m.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	st := m.Status()
	if !st.Ready || st.Stalled || st.Version != "0.1.0" || st.Status != "ready" {
		t.Fatalf("status = %+v", st)
	}
	if !strings.Contains(buf.String(), "mfgraph module ready") {
		t.Fatalf("no ready log: %s", buf.String())
	}
}

// TestMonitorStalledOutbox covers W5's key point: HTTP 200 with
// checks.outbox=stalled must be treated as an alert, not as healthy.
func TestMonitorStalledOutbox(t *testing.T) {
	body := `{"status":"ready","version":"0.1.0","checks":{"db":"ok","storage":"ok","outbox":"stalled"},
	 "outbox":{"pending":2,"oldest_pending_at":"2026-11-17T14:57:44.589501Z","stalled_since":"2026-11-17T14:57:44.598144Z",
	 "last_error":"Data too long for column 'actor_id'"}}`
	socket := startReadyServer(t, readyBody(body))
	var buf bytes.Buffer
	m := newTestMonitor(t, socket, &buf)
	var hooked atomic.Int32
	m.StalledHook = func(MonitorStatus) { hooked.Add(1) }
	if err := m.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	st := m.Status()
	if !st.Ready {
		t.Fatal("a 200 /readyz is still ready")
	}
	if !st.Stalled {
		t.Fatalf("stalled not detected: %+v", st)
	}
	if st.Outbox == nil || st.Outbox.Pending != 2 || !strings.Contains(st.Outbox.LastError, "actor_id") {
		t.Fatalf("outbox = %+v", st.Outbox)
	}
	if hooked.Load() != 1 {
		t.Fatalf("stalled hook calls = %d", hooked.Load())
	}
	logs := buf.String()
	if !strings.Contains(logs, "outbox stalled") || !strings.Contains(logs, "actor_id") {
		t.Fatalf("stalled alert missing from logs: %s", logs)
	}
	// Second tick: still stalled, but the alert is logged once per transition.
	if err := m.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(buf.String(), "outbox stalled"); n != 1 {
		t.Fatalf("stalled alert logged %d times", n)
	}
}

// TestMonitorNotReady: 503 schema_behind is a not-ready state with details.
func TestMonitorNotReady(t *testing.T) {
	socket := startReadyServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"unavailable","details":{"check":"db","reason":"schema_behind","missing":["mfgraph/0009_actor_types"]}}`))
	}))
	var buf bytes.Buffer
	m := newTestMonitor(t, socket, &buf)
	if err := m.Tick(context.Background()); err != nil {
		t.Fatalf("503 is not a transport error: %v", err)
	}
	st := m.Status()
	if st.Ready || st.Stalled {
		t.Fatalf("status = %+v", st)
	}
	if !strings.Contains(buf.String(), "not ready") || !strings.Contains(buf.String(), "schema_behind") {
		t.Fatalf("not-ready log missing: %s", buf.String())
	}
}

// TestMonitorMissingOutboxCheck warns when the body has no checks.outbox.
func TestMonitorMissingOutboxCheck(t *testing.T) {
	socket := startReadyServer(t, readyBody(`{"status":"ready","checks":{"db":"ok","storage":"ok"}}`))
	var buf bytes.Buffer
	m := newTestMonitor(t, socket, &buf)
	if err := m.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "no checks.outbox") {
		t.Fatalf("missing outbox check not logged: %s", buf.String())
	}
}

// TestMonitorUnreachable records the failure without panicking.
func TestMonitorUnreachable(t *testing.T) {
	socket := filepath.Join(os.TempDir(), "mfgraph-missing-probe.sock")
	_ = os.Remove(socket)
	var buf bytes.Buffer
	m := newTestMonitor(t, socket, &buf)
	if err := m.Tick(context.Background()); err == nil {
		t.Fatal("unreachable socket should be an error")
	}
	st := m.Status()
	if st.Ready || st.LastError == "" {
		t.Fatalf("status = %+v", st)
	}
	if !strings.Contains(buf.String(), "readiness probe failed") {
		t.Fatalf("probe failure not logged: %s", buf.String())
	}
}

func TestProbeReady(t *testing.T) {
	ok := startReadyServer(t, readyBody(`{"status":"ready","checks":{"outbox":"ok"}}`))
	if err := probeReady(context.Background(), ok); err != nil {
		t.Fatalf("ready probe: %v", err)
	}
	unready := startReadyServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"unavailable"}`))
	}))
	if err := probeReady(context.Background(), unready); err == nil {
		t.Fatal("503 should not be ready")
	}
	_ = time.Second
}
