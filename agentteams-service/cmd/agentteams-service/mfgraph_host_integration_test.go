package main

// Host-side MFGraph M1.0a integration test against the real module binary and
// a MySQL/seekdb instance. It is skipped unless both env vars are set (host
// CI without the release artifact and database stays green); with
// MFGRAPH_IT_REQUIRE=1 it fails instead of skipping, so CI cannot report a
// green run that never executed the test:
//
//	MFGRAPH_IT_RELEASE_DIR=/release \
//	MFGRAPH_IT_DB_DSN='root:@tcp(d41-it-seekdb:2881)/?parseTime=true' \
//	go test -run TestMFGraphHostIntegration -v ./cmd/agentteams-service/
//
// /release must contain unpack/ + sha256sums.txt + BUILDINFO.txt + the
// linux-amd64 tar.zst of any module release. Every schema this test
// creates is dropped again (isolated per-run names).
//
// The host proxy uses the module contract's upload limits (1 GiB, 600s), and
// the test uploads and reads a file larger than the historical 8 MiB proxy
// cap, exercising content extents through the host.
// MFGRAPH_IT_STORAGE selects posix (the default) or s3. In s3 mode the test
// requires MFGRAPH_BLOB_BACKEND=s3 and MFGRAPH_S3_ENDPOINT, MFGRAPH_S3_BUCKET,
// AWS_REGION, AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY; the supervised
// module child inherits them from this test process.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	mysql "github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/mfgraph"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/opsqual"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/outbox"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/supervisor"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// integrationLease always grants the publisher the writer role (single-writer
// mechanics are unit-tested against ops.runtime_leases in the outbox package).
type integrationLease struct{}

func (integrationLease) Acquire(context.Context, string, string, time.Duration) (bool, error) {
	return true, nil
}

type recordingModuleSink struct {
	mu     sync.Mutex
	events []outbox.ModuleEvent
}

func (s *recordingModuleSink) PublishModuleEvent(_ context.Context, ev outbox.ModuleEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return nil
}

func integrationLogger(t *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func dsnWithDB(t *testing.T, base, db string) string {
	t.Helper()
	cfg, err := mysql.ParseDSN(base)
	if err != nil {
		t.Fatalf("parse db dsn: %v", err)
	}
	cfg.DBName = db
	cfg.ParseTime = true
	return cfg.FormatDSN()
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, what string, fn func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		ok, detail := fn()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s: %s", what, detail)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// unixReadyz GETs /readyz over the module UDS.
func unixReadyz(socket string) (*mfgraph.ReadyReport, int, error) {
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: 5 * time.Second}
		return d.DialContext(ctx, "unix", socket)
	}}, Timeout: 5 * time.Second}
	resp, err := client.Get("http://module/readyz")
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var report mfgraph.ReadyReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, resp.StatusCode, err
	}
	return &report, resp.StatusCode, nil
}

func copyAll(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o755)
	})
	if err != nil {
		t.Fatalf("copy %s: %v", src, err)
	}
}

// TestMFGraphHostIntegration is the - end-to-end host wiring check.
func TestMFGraphHostIntegration(t *testing.T) {
	release := os.Getenv("MFGRAPH_IT_RELEASE_DIR")
	baseDSN := os.Getenv("MFGRAPH_IT_DB_DSN")
	var missing []string
	if release == "" {
		missing = append(missing, "MFGRAPH_IT_RELEASE_DIR")
	}
	if baseDSN == "" {
		missing = append(missing, "MFGRAPH_IT_DB_DSN")
	}
	if len(missing) > 0 {
		if os.Getenv("MFGRAPH_IT_REQUIRE") == "1" {
			t.Fatalf("MFGRAPH_IT_REQUIRE=1 but missing %s", strings.Join(missing, ", "))
		}
		t.Skip("set MFGRAPH_IT_RELEASE_DIR and MFGRAPH_IT_DB_DSN for the host integration test")
	}
	storageMode := os.Getenv("MFGRAPH_IT_STORAGE")
	if storageMode == "" {
		storageMode = "posix"
	}
	switch storageMode {
	case "posix":
		if backend := os.Getenv("MFGRAPH_BLOB_BACKEND"); backend != "" && backend != "posix" {
			t.Fatalf("MFGRAPH_IT_STORAGE=posix but MFGRAPH_BLOB_BACKEND=%q", backend)
		}
	case "s3":
		if backend := os.Getenv("MFGRAPH_BLOB_BACKEND"); backend != "s3" {
			t.Fatalf("MFGRAPH_IT_STORAGE=s3 requires MFGRAPH_BLOB_BACKEND=s3, got %q", backend)
		}
		required := []string{"MFGRAPH_S3_ENDPOINT", "MFGRAPH_S3_BUCKET", "AWS_REGION", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"}
		var missing []string
		for _, name := range required {
			if os.Getenv(name) == "" {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			t.Fatalf("MFGRAPH_IT_STORAGE=s3 but missing %s", strings.Join(missing, ", "))
		}
	default:
		t.Fatalf("unknown MFGRAPH_IT_STORAGE=%q (want posix or s3)", storageMode)
	}
	t.Logf("host integration storage mode: %s", storageMode)
	ctx := context.Background()
	admin, err := sql.Open("mysql", baseDSN)
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	if err := admin.PingContext(ctx); err != nil {
		t.Fatalf("admin db ping: %v", err)
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000_000)
	mfDB, opsDB := "mfgraph_it_"+suffix, "ops_it_"+suffix
	mustExec(t, admin, "CREATE DATABASE `"+mfDB+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin")
	mustExec(t, admin, "CREATE DATABASE `"+opsDB+"`")
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP DATABASE IF EXISTS `" + mfDB + "`")
		_, _ = admin.Exec("DROP DATABASE IF EXISTS `" + opsDB + "`")
	})
	opsPool, err := sql.Open("mysql", dsnWithDB(t, baseDSN, opsDB))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opsPool.Close() })
	ddl, err := os.ReadFile("../../migrations/ops/0029-module-outbox.sql")
	if err != nil {
		t.Fatalf("read 0029 ddl: %v", err)
	}
	mustExec(t, opsPool, string(ddl))

	// ---- : convert the real release bundle ----
	dir := t.TempDir()
	bundleDir := filepath.Join(dir, "unpack")
	copyAll(t, filepath.Join(release, "unpack"), bundleDir)
	for _, name := range []string{"sha256sums.txt", "BUILDINFO.txt"} {
		raw, err := os.ReadFile(filepath.Join(release, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	archives, err := filepath.Glob(filepath.Join(release, "mfgraph-*-linux-amd64.tar.zst"))
	if err != nil || len(archives) == 0 {
		t.Fatalf("no amd64 archive under %s", release)
	}
	archive := filepath.Join(dir, filepath.Base(archives[0]))
	{
		raw, err := os.ReadFile(archives[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(archive, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	conv, err := module.WriteHostManifest(module.HostManifestOptions{
		BundleDir: bundleDir, SHA256SumsPath: filepath.Join(dir, "sha256sums.txt"),
		BuildInfoPath: filepath.Join(dir, "BUILDINFO.txt"), ArchivePath: archive, Channel: "alpha",
	})
	if err != nil {
		t.Fatalf("W1 convert: %v", err)
	}
	if conv.Manifest.Module != "mfgraph" || conv.Manifest.Channel != "alpha" || len(conv.Manifest.Files) < 10 {
		t.Fatalf("W1 manifest = %+v", conv.Manifest)
	}
	t.Logf("W1 PASS: module=%s version=%s channel=%s files=%d digest=%s",
		conv.Manifest.Module, conv.Manifest.Version, conv.Manifest.Channel, len(conv.Manifest.Files), conv.Manifest.Digest())

	mfCfg := mfgraph.Config{
		DSN: dsnWithDB(t, baseDSN, mfDB), OpsDSN: dsnWithDB(t, baseDSN, opsDB),
		DataDir: filepath.Join(dir, "data"), TenantID: mfgraph.DefaultTenantID,
		Socket: filepath.Join(dir, "run", "mfgraph.sock"), InternalToken: "integration-module-token",
		OutboxTable: opsDB + ".module_outbox",
	}
	if err := mfCfg.Validate(); err != nil {
		t.Fatalf("mfgraph config: %v", err)
	}
	if err := os.MkdirAll(mfCfg.DataDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// ---- : install + activation-window migrations with the module env ----
	mgr := &module.Manager{Root: filepath.Join(dir, "modules"), KernelVersion: "0.1.0", Env: mfgraph.MigrationEnvFunc(mfCfg)}
	inst, err := mgr.Install(ctx, bundleDir, conv.ManifestPath)
	if err != nil {
		t.Fatalf("W2 install: %v", err)
	}
	// The real binary with no module env fails clearly (memo §2.3).
	noEnvOut := runInstalledMigration(t, inst.Path, nil)
	// The module names the missing variable (MFGRAPH_DSN or its documented
	// alias MFGRAPH_DB_DSN) and never echoes a value.
	if !strings.Contains(noEnvOut, "MFGRAPH_DSN") && !strings.Contains(noEnvOut, "MFGRAPH_DB_DSN") {
		t.Fatalf("W2 missing-env output does not name the DSN variable: %s", noEnvOut)
	}
	t.Logf("W2 missing-env failure is clear: %s", strings.TrimSpace(noEnvOut))
	// Run the real migrate command twice with ONLY MFGRAPH_DSN, as the module
	// contract requires; the second run is a no-op.
	for i := 0; i < 2; i++ {
		out := runInstalledMigration(t, inst.Path, []string{"MFGRAPH_DSN=" + mfCfg.DSN})
		if strings.Contains(out, `"level":"ERROR"`) {
			t.Fatalf("W2 migrate run %d reported an error: %s", i+1, out)
		}
	}
	// Manager.MigrateVersion (the activation-window path) also succeeds and
	// writes its marker.
	if err := mgr.MigrateVersion(ctx, "mfgraph", inst.Version); err != nil {
		t.Fatalf("W2 MigrateVersion: %v", err)
	}
	if err := mgr.MigrateVersion(ctx, "mfgraph", inst.Version); err != nil {
		t.Fatalf("W2 MigrateVersion retry: %v", err)
	}
	mfPool, err := sql.Open("mysql", mfCfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mfPool.Close() })
	mfMigrations, err := filepath.Glob(filepath.Join(inst.Path, "migrations", "*.sql"))
	if err != nil {
		t.Fatal(err)
	}
	assertSchemaMigrations(t, mfPool, inst.Path, len(mfMigrations))
	// No kernel tables in the module schema.
	var kernelTables int
	if err := mfPool.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name IN ('projects','principals')", mfDB).Scan(&kernelTables); err != nil {
		t.Fatal(err)
	}
	if kernelTables != 0 {
		t.Fatalf("W2 module schema has kernel tables: %d", kernelTables)
	}
	t.Logf("W2 PASS: migrate x2 with only MFGRAPH_DSN; %d schema_migrations rows for component mfgraph; no kernel tables; manager marker idempotent", len(mfMigrations))

	// ---- : activate, start, readyz, crash restart, SIGTERM ----
	if err := mgr.Activate(ctx, "mfgraph", inst.Version, nil); err != nil {
		t.Fatalf("W3 activate: %v", err)
	}
	sup := supervisor.New(integrationLogger(t))
	rt := mfgraph.NewRuntime(mgr, mfCfg, sup, integrationLogger(t))
	t.Cleanup(rt.Shutdown)
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("W3 start: %v", err)
	}
	t.Cleanup(func() { _ = rt.Stop() })
	waitFor(t, 60*time.Second, "module healthy", func() (bool, string) {
		st, ok := rt.Status()
		return ok && st.State == supervisor.StateHealthy, fmt.Sprintf("%+v", st)
	})
	report, code, err := unixReadyz(mfCfg.Socket)
	if err != nil || code != 200 {
		t.Fatalf("W3 readyz: code=%d err=%v", code, err)
	}
	if report.Status != "ready" || report.Checks["outbox"] != "ok" {
		t.Fatalf("W3 readyz body = %+v", report)
	}
	info, err := os.Stat(mfCfg.Socket)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("W3 socket mode = %v (%v)", info, err)
	}
	st, _ := rt.Status()
	if st.PID == 0 || st.Version != conv.Manifest.Version {
		t.Fatalf("W3 status = %+v", st)
	}
	// crash restart
	if err := syscall.Kill(st.PID, syscall.SIGKILL); err != nil {
		t.Fatalf("W3 kill: %v", err)
	}
	waitFor(t, 30*time.Second, "crash restart", func() (bool, string) {
		cur, _ := rt.Status()
		return cur.State == supervisor.StateHealthy && cur.Restarts >= 1 && cur.PID != st.PID, fmt.Sprintf("%+v", cur)
	})
	// SIGTERM within the 8s module budget
	stopStart := time.Now()
	if err := rt.Stop(); err != nil {
		t.Fatalf("W3 stop: %v", err)
	}
	stopElapsed := time.Since(stopStart)
	if stopElapsed > 8*time.Second {
		t.Fatalf("W3 SIGTERM took %s", stopElapsed)
	}
	if _, err := os.Stat(mfCfg.Socket); !os.IsNotExist(err) {
		t.Fatalf("W3 socket not removed: %v", err)
	}
	t.Logf("W3 PASS: pid=%d readyz=ready/outbox=ok socket=0600 crash-restart pid changed SIGTERM=%.2fs socket removed", st.PID, stopElapsed.Seconds())

	// Restart for the proxy/outbox walk-through.
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("W3 restart: %v", err)
	}
	waitFor(t, 60*time.Second, "module healthy again", func() (bool, string) {
		return rt.Healthy(), "not healthy"
	})

	// ---- : internal proxy through bearer + verified-claims guards ----
	limits := supervisor.ProxyLimits{
		RouteMaxBody: map[string]int64{
			"/internal/v1/mfgraph/objects/": 1 << 30,
			"/internal/v1/mfgraph/uploads/": 1 << 30,
		},
		RouteTimeout: map[string]time.Duration{
			"/internal/v1/mfgraph/objects/": 600 * time.Second,
			"/internal/v1/mfgraph/uploads/": 600 * time.Second,
		},
	}
	mux := http.NewServeMux()
	mountMFGraphInternal(mux, rt, limits)
	mux.HandleFunc("GET /internal/v1/modules/mfgraph/events", (&mfgraphEventsHandler{db: opsPool}).ServeHTTP)
	verifier := &task.ClaimsVerifier{Audience: "agentteams-service", Secret: proxyClaimsSecret}
	srv := httptest.NewServer(task.BearerGuard(proxyInternalToken, verifier.Middleware(mux)))
	t.Cleanup(srv.Close)
	// 401 without token; 401 without claims.
	noAuth, _ := http.NewRequest(http.MethodGet, srv.URL+"/internal/v1/mfgraph/workspaces/x", nil)
	if code, _ := doRequest(t, noAuth); code != http.StatusUnauthorized {
		t.Fatalf("W4 no-token = %d", code)
	}
	noClaims, _ := http.NewRequest(http.MethodGet, srv.URL+"/internal/v1/mfgraph/workspaces/x", nil)
	noClaims.Header.Set("Authorization", "Bearer "+proxyInternalToken)
	if code, _ := doRequest(t, noClaims); code != http.StatusUnauthorized {
		t.Fatalf("W4 no-claims = %d", code)
	}
	project := "01M7N5PE2G0PDA9TDZZD6Z1F0A"
	payload := []byte("hello")
	// create workspace
	createReq := signedClaimsRequestFor(t, http.MethodPost, srv.URL+"/internal/v1/mfgraph/workspaces", strings.NewReader(`{"project_id":"`+project+`","display_name":"host-it"}`), project)
	createReq.Header.Set("Content-Type", "application/json")
	code, body := doRequest(t, createReq)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("W4 create workspace = %d %s", code, body)
	}
	var wsOut struct {
		WorkspaceID  string `json:"workspace_id"`
		MainBranchID string `json:"main_branch_id"`
	}
	if err := json.Unmarshal(body, &wsOut); err != nil || wsOut.WorkspaceID == "" || wsOut.MainBranchID == "" {
		t.Fatalf("W4 workspace body = %s (%v)", body, err)
	}
	// small upload through the proxy
	upReq := signedClaimsRequestFor(t, http.MethodPut, srv.URL+"/internal/v1/mfgraph/objects/"+wsOut.WorkspaceID, bytes.NewReader(payload), project)
	upReq.Header.Set("Content-Type", "application/octet-stream")
	code, body = doRequest(t, upReq)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("W4 upload = %d %s", code, body)
	}
	var upOut struct {
		Hash string `json:"hash"`
	}
	_ = json.Unmarshal(body, &upOut)
	wantSum := sha256.Sum256(payload)
	if upOut.Hash != "sha256:"+hex.EncodeToString(wantSum[:]) {
		t.Fatalf("W4 upload hash = %q", upOut.Hash)
	}
	// Exceed both AT's historical 8 MiB proxy body cap and MFGraph's 1 MiB
	// small-file threshold: this exercises the required 1 GiB/600s upload
	// limit and the content-extent layout through the host proxy.
	largePayload := make([]byte, 9<<20)
	for i := range largePayload {
		largePayload[i] = byte(i % 251)
	}
	largeUpReq := signedClaimsRequestFor(t, http.MethodPut, srv.URL+"/internal/v1/mfgraph/objects/"+wsOut.WorkspaceID, bytes.NewReader(largePayload), project)
	largeUpReq.Header.Set("Content-Type", "application/octet-stream")
	code, body = doRequest(t, largeUpReq)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("W4 large upload = %d %s", code, body)
	}
	var largeUpOut struct {
		Hash string `json:"hash"`
	}
	_ = json.Unmarshal(body, &largeUpOut)
	largeSum := sha256.Sum256(largePayload)
	if largeUpOut.Hash != "sha256:"+hex.EncodeToString(largeSum[:]) {
		t.Fatalf("W4 large upload hash = %q", largeUpOut.Hash)
	}
	// commit
	commitBody := fmt.Sprintf(`{"branch_id":%q,"expected_generation":1,"message":"host-it","changes":[{"path":"f.txt","hash":%q},{"path":"large.bin","hash":%q}]}`, wsOut.MainBranchID, upOut.Hash, largeUpOut.Hash)
	commitReq := signedClaimsRequestFor(t, http.MethodPost, srv.URL+"/internal/v1/mfgraph/workspaces/"+wsOut.WorkspaceID+"/commits", strings.NewReader(commitBody), project)
	commitReq.Header.Set("Content-Type", "application/json")
	code, body = doRequest(t, commitReq)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("W4 commit = %d %s", code, body)
	}
	var commitOut struct {
		SnapshotID string `json:"snapshot_id"`
	}
	_ = json.Unmarshal(body, &commitOut)
	if commitOut.SnapshotID == "" {
		t.Fatalf("W4 commit body = %s", body)
	}
	// tree + download
	code, body = doRequest(t, signedClaimsRequestFor(t, http.MethodGet, srv.URL+"/internal/v1/mfgraph/snapshots/"+commitOut.SnapshotID+"/tree", nil, project))
	if code != http.StatusOK || !strings.Contains(string(body), "f.txt") || !strings.Contains(string(body), "large.bin") {
		t.Fatalf("W4 tree = %d %s", code, body)
	}
	code, body = doRequest(t, signedClaimsRequestFor(t, http.MethodGet, srv.URL+"/internal/v1/mfgraph/snapshots/"+commitOut.SnapshotID+"/file?path=f.txt", nil, project))
	if code != http.StatusOK || string(body) != string(payload) {
		t.Fatalf("W4 download = %d %q", code, body)
	}
	code, body = doRequest(t, signedClaimsRequestFor(t, http.MethodGet, srv.URL+"/internal/v1/mfgraph/snapshots/"+commitOut.SnapshotID+"/file?path=large.bin", nil, project))
	if code != http.StatusOK || !bytes.Equal(body, largePayload) {
		t.Fatalf("W4 large download = %d (%d bytes, want %d)", code, len(body), len(largePayload))
	}
	// Second commit + restore complete the M1.0a event sequence (the module
	// emits workspace_created, branch_created, 2x commit_created,
	// snapshot_restored and 3x branch_updated = 8 rows for row 7).
	second := []byte("second")
	up2 := signedClaimsRequestFor(t, http.MethodPut, srv.URL+"/internal/v1/mfgraph/objects/"+wsOut.WorkspaceID, bytes.NewReader(second), project)
	up2.Header.Set("Content-Type", "application/octet-stream")
	code, body = doRequest(t, up2)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("W4 second upload = %d %s", code, body)
	}
	var up2Out struct {
		Hash string `json:"hash"`
	}
	_ = json.Unmarshal(body, &up2Out)
	commit2Body := fmt.Sprintf(`{"branch_id":%q,"expected_generation":2,"message":"host-it-2","changes":[{"path":"docs/b.txt","hash":%q}]}`, wsOut.MainBranchID, up2Out.Hash)
	commit2Req := signedClaimsRequestFor(t, http.MethodPost, srv.URL+"/internal/v1/mfgraph/workspaces/"+wsOut.WorkspaceID+"/commits", strings.NewReader(commit2Body), project)
	commit2Req.Header.Set("Content-Type", "application/json")
	code, body = doRequest(t, commit2Req)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("W4 second commit = %d %s", code, body)
	}
	restoreBody := fmt.Sprintf(`{"branch_id":%q,"expected_generation":3}`, wsOut.MainBranchID)
	restoreReq := signedClaimsRequestFor(t, http.MethodPost, srv.URL+"/internal/v1/mfgraph/snapshots/"+commitOut.SnapshotID+"/restore", strings.NewReader(restoreBody), project)
	restoreReq.Header.Set("Content-Type", "application/json")
	code, body = doRequest(t, restoreReq)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("W4 restore = %d %s", code, body)
	}
	// cross-project 404 and /api/v1 404
	otherProject := "01M7N5PE2G0PDA9TDZZD6Z1F0B"
	code, _ = doRequest(t, signedClaimsRequestFor(t, http.MethodGet, srv.URL+"/internal/v1/mfgraph/workspaces/"+wsOut.WorkspaceID, nil, otherProject))
	if code != http.StatusNotFound {
		t.Fatalf("W4 cross-project = %d, want 404", code)
	}
	code, _ = doRequest(t, signedClaimsRequestFor(t, http.MethodGet, srv.URL+"/internal/v1/mfgraph/api/v1/workspaces/"+wsOut.WorkspaceID, nil, project))
	if code != http.StatusNotFound {
		t.Fatalf("W4 /api/v1 = %d, want 404", code)
	}
	// /projects is 404 under the module prefix.
	code, _ = doRequest(t, signedClaimsRequestFor(t, http.MethodGet, srv.URL+"/internal/v1/mfgraph/projects", nil, project))
	if code != http.StatusNotFound {
		t.Fatalf("W4 /projects = %d, want 404", code)
	}
	t.Logf("W4 PASS: 401(no token)/401(no claims); workspace=%s snapshot=%s upload+download sha256 ok (incl. %d MiB extents upload/read); cross-project 404; /api/v1 404", wsOut.WorkspaceID, commitOut.SnapshotID, len(largePayload)>>20)

	// ---- : minimum publisher drains the real ops.module_outbox rows ----
	waitFor(t, 30*time.Second, "outbox rows", func() (bool, string) {
		var n int
		if err := opsPool.QueryRowContext(ctx, "SELECT COUNT(*) FROM module_outbox WHERE module='mfgraph' AND scope_id=?", project).Scan(&n); err != nil {
			return false, err.Error()
		}
		return n >= 8, fmt.Sprintf("pending rows=%d", n)
	})
	var pending int
	if err := opsPool.QueryRowContext(ctx, "SELECT COUNT(*) FROM module_outbox WHERE module='mfgraph' AND scope_id=? AND status='pending'", project).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending < 8 {
		t.Fatalf("W5 pending rows = %d, want the M1.0a event set", pending)
	}
	// The publisher resolves ops.module_outbox through the process-wide schema
	// qualifier (set from the service OPS DSN at boot); point it at this test's
	// isolated ops schema and restore the default afterwards.
	oldOpsSchema := opsqual.Schema()
	opsqual.Set(opsDB)
	t.Cleanup(func() { opsqual.Set(oldOpsSchema) })
	sink := &recordingModuleSink{}
	pub := &outbox.ModulePublisher{
		DB: opsPool, Sink: sink, Lease: integrationLease{}, LeaseHolder: "integration",
		Interval: time.Hour, Log: integrationLogger(t),
	}
	var debugOnce sync.Once
	waitFor(t, 30*time.Second, "publisher drain", func() (bool, string) {
		n, err := pub.Tick(ctx)
		if err != nil {
			return false, err.Error()
		}
		var remaining int
		if err := opsPool.QueryRowContext(ctx, "SELECT COUNT(*) FROM module_outbox WHERE module='mfgraph' AND scope_id=? AND status='pending'", project).Scan(&remaining); err != nil {
			return false, err.Error()
		}
		if remaining > 0 {
			debugOnce.Do(func() {
				var available, dbNow, status, moduleName string
				_ = opsPool.QueryRowContext(ctx, "SELECT available_at, UTC_TIMESTAMP(6), status, module FROM module_outbox WHERE module='mfgraph' AND scope_id=? ORDER BY id LIMIT 1", project).Scan(&available, &dbNow, &status, &moduleName)
				t.Logf("W5 debug: tick published=%d remaining=%d row(available_at=%s status=%s module=%s) db_now=%s", n, remaining, available, status, moduleName, dbNow)
			})
		}
		return remaining == 0, fmt.Sprintf("remaining=%d", remaining)
	})
	status := pub.Status()
	if status.Published < 8 || status.Failed != 0 || status.Stalled {
		t.Fatalf("W5 publisher status = %+v", status)
	}
	rows, err := opsPool.QueryContext(ctx, "SELECT id, event_id, event_kind, status, attempts, published_at, last_error FROM module_outbox WHERE module='mfgraph' AND scope_id=? ORDER BY id", project)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var lastID int64
	for rows.Next() {
		var id, attempts int64
		var eventID, kind, rowStatus string
		var publishedAt sql.NullTime
		var lastError sql.NullString
		if err := rows.Scan(&id, &eventID, &kind, &rowStatus, &attempts, &publishedAt, &lastError); err != nil {
			t.Fatal(err)
		}
		if id <= lastID {
			t.Fatalf("W5 rows not in id order: %d after %d", id, lastID)
		}
		lastID = id
		if rowStatus != "published" || attempts != 1 || !publishedAt.Valid || lastError.Valid {
			t.Fatalf("W5 row %d = status %s attempts %d published %v last_error %v", id, rowStatus, attempts, publishedAt.Valid, lastError)
		}
		if !strings.HasPrefix(kind, "mfgraph.") || len(eventID) != 64 {
			t.Fatalf("W5 row %d kind/event_id = %q %q", id, kind, eventID)
		}
	}
	// duplicate delivery: nothing is pending after the drain, so a second tick
	// publishes 0 (the unique index on event_id is the module-side dedupe key).
	if n, err := pub.Tick(ctx); err != nil || n != 0 {
		t.Fatalf("W5 second tick = %d, %v", n, err)
	}
	var uniqueIndexes int
	if err := opsPool.QueryRowContext(ctx, "SELECT COUNT(DISTINCT index_name) FROM information_schema.statistics WHERE table_schema=? AND table_name='module_outbox' AND column_name='event_id' AND non_unique=0", opsDB).Scan(&uniqueIndexes); err != nil {
		t.Fatal(err)
	}
	if uniqueIndexes == 0 {
		t.Fatal("W5 ops.module_outbox has no unique index on event_id")
	}
	if len(sink.events) < 8 {
		t.Fatalf("W5 sink saw %d events", len(sink.events))
	}
	for i := 1; i < len(sink.events); i++ {
		if sink.events[i].ID <= sink.events[i-1].ID {
			t.Fatalf("W5 sink order not by id: %d after %d", sink.events[i].ID, sink.events[i-1].ID)
		}
	}
	t.Logf("W5 PASS: %d pending -> published (attempts=1, published_at set, last_error null); publisher status published=%d failed=%d stalled=%v; event_id unique index present",
		len(sink.events), status.Published, status.Failed, status.Stalled)

	// ---- : the events discovery endpoint reads the real outbox rows ----
	code, body = doRequest(t, signedClaimsRequestFor(t, http.MethodGet, srv.URL+"/internal/v1/modules/mfgraph/events?limit=200", nil, project))
	if code != http.StatusOK {
		t.Fatalf("W6 events = %d %s", code, body)
	}
	var eventsOut struct {
		ProjectID string            `json:"project_id"`
		Events    []json.RawMessage `json:"events"`
	}
	if err := json.Unmarshal(body, &eventsOut); err != nil || eventsOut.ProjectID != project || len(eventsOut.Events) < 8 {
		t.Fatalf("W6 events body = %s (%v)", body, err)
	}
	code, body = doRequest(t, signedClaimsRequestFor(t, http.MethodGet, srv.URL+"/internal/v1/modules/mfgraph/events?limit=200", nil, otherProject))
	if code != http.StatusOK {
		t.Fatalf("W6 other-project events = %d %s", code, body)
	}
	var otherEventsOut struct {
		ProjectID string            `json:"project_id"`
		Events    []json.RawMessage `json:"events"`
	}
	if err := json.Unmarshal(body, &otherEventsOut); err != nil || otherEventsOut.ProjectID != otherProject || len(otherEventsOut.Events) != 0 {
		t.Fatalf("W6 other-project events body = %s (%v)", body, err)
	}
	t.Logf("W6 PASS: events=%d for project, 0 for another project", len(eventsOut.Events))
}

// runInstalledMigration runs the installed module's migrate command with exactly
// the given env plus PATH/HOME, returning combined output (the module names a
// missing variable, never its value).
func runInstalledMigration(t *testing.T, installedDir string, env []string) string {
	t.Helper()
	man, err := module.InstalledManifest(installedDir)
	if err != nil {
		t.Fatalf("installed manifest: %v", err)
	}
	if man.Migrations == nil || len(man.Migrations.Command) == 0 {
		t.Fatal("installed manifest has no migration command")
	}
	cmd := exec.Command(man.Migrations.Command[0], man.Migrations.Command[1:]...)
	cmd.Dir = installedDir
	base := []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/tmp"}
	cmd.Env = append(base, env...)
	out, err := cmd.CombinedOutput()
	text := string(out)
	if len(env) == 0 {
		if err == nil {
			t.Fatalf("migrate without MFGRAPH_DSN unexpectedly succeeded: %s", text)
		}
		return text
	}
	if err != nil {
		t.Fatalf("migrate with env failed: %v\n%s", err, text)
	}
	return text
}

// assertSchemaMigrations checks the module recorded all bundle migrations
// with the bundle file checksums.
func assertSchemaMigrations(t *testing.T, db *sql.DB, installedDir string, want int) {
	t.Helper()
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM schema_migrations WHERE component='mfgraph'").Scan(&count); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if count != want {
		t.Fatalf("schema_migrations count = %d, want %d", count, want)
	}
	files, err := filepath.Glob(filepath.Join(installedDir, "migrations", "*.sql"))
	if err != nil {
		t.Fatal(err)
	}
	wantSums := map[string]string{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		wantSums[strings.TrimSuffix(filepath.Base(f), ".sql")] = hex.EncodeToString(sum[:])
	}
	rows, err := db.Query("SELECT version, checksum FROM schema_migrations WHERE component='mfgraph'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var version, checksum string
		if err := rows.Scan(&version, &checksum); err != nil {
			t.Fatal(err)
		}
		seen++
		wantSum, ok := wantSums[version]
		if !ok {
			t.Fatalf("schema_migrations has unknown version %q", version)
		}
		if checksum != wantSum {
			t.Fatalf("version %q checksum = %q, want %q", version, checksum, wantSum)
		}
	}
	if seen != want {
		t.Fatalf("schema_migrations read %d rows, want %d", seen, want)
	}
}
