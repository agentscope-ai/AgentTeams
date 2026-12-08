package mfgraph

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/supervisor"
)

// TestMFGraphHelperProcess is the child side of the runtime tests: a fake
// module process that speaks the UDS health protocol and exits on SIGTERM.
func TestMFGraphHelperProcess(t *testing.T) {
	socket := os.Getenv("MODULE_SOCKET")
	if socket == "" || !helperMarker() {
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
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ready","version":"0.1.0","checks":{"db":"ok","storage":"ok","outbox":"ok"}}`))
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	<-sig
	_ = srv.Close()
}

// helperMarker reports whether this process was spawned as the fake module
// (the runtime command carries the marker argument).
func helperMarker() bool {
	for _, arg := range os.Args {
		if arg == "mfgraph-helper" {
			return true
		}
	}
	return false
}

func testRuntimeLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(ioDiscard{}, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// ioDiscard avoids importing io just for a writer in this test file.
type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) { return len(p), nil }

// writeInstalledBundle creates a fake source bundle whose runtime entrypoint
// is this test binary in helper mode, converts it to a host manifest (W1
// path), installs and activates it under modulesRoot.
func writeInstalledBundle(t *testing.T, root, version string, modulesRoot string) *module.Manager {
	t.Helper()
	bundleDir := filepath.Join(root, "bundle-"+version)
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte("runtime-payload-" + version)
	if err := os.WriteFile(filepath.Join(bundleDir, "payload.txt"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	src := map[string]any{
		"id": "mfgraph", "version": version, "protocol": 1,
		// The last entry is the platform the tests run on, so the
		// production CheckPlatform gate also passes on non-linux dev hosts.
		"platforms": []string{"linux/amd64", "linux/arm64", runtime.GOOS + "/" + runtime.GOARCH},
		"runtime": map[string]any{
			"type": "binary", "entrypoint": []string{os.Args[0]},
			"args": []string{"-test.run=TestMFGraphHelperProcess", "--", "mfgraph-helper"},
		},
		"health": map[string]any{"path": "/healthz", "ready": "/readyz", "timeout_seconds": 15},
		"routes": []string{"/internal/v1/mfgraph/*"},
	}
	raw, err := json.MarshalIndent(src, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	// The source manifest is called manifest.json inside the bundle.
	if err := os.WriteFile(filepath.Join(bundleDir, module.SourceManifestName), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := module.WriteHostManifest(module.HostManifestOptions{BundleDir: bundleDir, Channel: "alpha"})
	if err != nil {
		t.Fatalf("convert fake bundle: %v", err)
	}
	mgr := &module.Manager{Root: modulesRoot, KernelVersion: "0.1.0"}
	if _, err := mgr.Install(context.Background(), bundleDir, res.ManifestPath); err != nil {
		t.Fatalf("install: %v", err)
	}
	if err := mgr.Activate(context.Background(), "mfgraph", version, nil); err != nil {
		t.Fatalf("activate: %v", err)
	}
	return mgr
}

func newTestRuntime(t *testing.T, mgr *module.Manager) (*Runtime, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "mfgraphrt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "mfgraph.sock")
	cfg := Config{
		DSN: "root:@tcp(db:2881)/mfgraph", DataDir: dir, TenantID: DefaultTenantID,
		Socket: socket, InternalToken: "test-module-token",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	rt := NewRuntime(mgr, cfg, supervisor.New(testRuntimeLogger()), testRuntimeLogger())
	t.Cleanup(rt.Shutdown)
	return rt, socket
}

// TestRuntimeStartReadyStop covers W3: the process starts from the installed
// manifest, becomes ready, stops on SIGTERM within the 8s module budget, and
// removes its socket.
func TestRuntimeStartReadyStop(t *testing.T) {
	root := t.TempDir()
	modulesRoot := filepath.Join(root, "modules")
	mgr := writeInstalledBundle(t, root, "0.1.0", modulesRoot)
	rt, socket := newTestRuntime(t, mgr)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	if !rt.Healthy() {
		st, _ := rt.Status()
		t.Fatalf("not healthy: %+v", st)
	}
	st, ok := rt.Status()
	if !ok || st.PID == 0 || st.Version != "0.1.0" {
		t.Fatalf("status = %+v ok=%v", st, ok)
	}
	info, err := os.Stat(socket)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %o, want 600", info.Mode().Perm())
	}
	if err := rt.ReadyWait(context.Background(), 5*time.Second); err != nil {
		t.Fatalf("ready wait: %v", err)
	}
	start := time.Now()
	if err := rt.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("SIGTERM stop took %s (>8s module budget)", elapsed)
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Fatalf("socket still present after stop: %v", err)
	}
	if st, _ := rt.Status(); st.State != supervisor.StateStopped {
		t.Fatalf("state after stop = %s", st.State)
	}
}

// TestRuntimeCrashRestart: the supervisor restarts a crashed module process
// (W3 crash restart), back on the same installed bytes.
func TestRuntimeCrashRestart(t *testing.T) {
	root := t.TempDir()
	modulesRoot := filepath.Join(root, "modules")
	mgr := writeInstalledBundle(t, root, "0.1.0", modulesRoot)
	rt, _ := newTestRuntime(t, mgr)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	st, _ := rt.Status()
	if err := syscall.Kill(st.PID, syscall.SIGKILL); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		cur, _ := rt.Status()
		if cur.State == supervisor.StateHealthy && cur.Restarts >= 1 && cur.PID != st.PID {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no crash restart observed: %+v", cur)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestRuntimeRestartOnActivatedVersion is the W3 activation path: after a new
// version is activated, the probe restarts the process onto that version's
// directory and waits for readiness.
func TestRuntimeRestartOnActivatedVersion(t *testing.T) {
	root := t.TempDir()
	modulesRoot := filepath.Join(root, "modules")
	mgr := writeInstalledBundle(t, root, "0.1.0", modulesRoot)
	rt, _ := newTestRuntime(t, mgr)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	// Install + activate v0.2.0, then run the activation probe.
	writeInstalledBundle(t, t.TempDir(), "0.2.0", modulesRoot)
	ok, detail := rt.Restart(context.Background())
	if !ok {
		t.Fatalf("activation restart failed: %s", detail)
	}
	st, _ := rt.Status()
	if st.Version != "0.2.0" || st.State != supervisor.StateHealthy {
		t.Fatalf("status after restart = %+v", st)
	}
}

// TestRuntimeNoInstalledBundle: enabling MFGraph without an activated bundle
// is not a boot failure; the activation probe reports it.
func TestRuntimeNoInstalledBundle(t *testing.T) {
	root := t.TempDir()
	mgr := &module.Manager{Root: filepath.Join(root, "modules")}
	rt, _ := newTestRuntime(t, mgr)
	if err := rt.Start(context.Background()); err != nil {
		t.Fatalf("start without bundle must not fail boot: %v", err)
	}
	if _, err := rt.Spec(); !errors.Is(err, module.ErrNotInstalled) {
		t.Fatalf("Spec error = %v", err)
	}
	if ok, detail := rt.Restart(context.Background()); ok || detail == "" {
		t.Fatalf("restart without bundle = %v %q", ok, detail)
	}
}
