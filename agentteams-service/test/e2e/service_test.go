//go:build e2e

// Package e2e runs the real agentteams-service binary against a real MySQL
// schema and a fake controller (the fake implements the controller's
// /internal/v1 contract). It covers what package
// tests cannot: process boot/shutdown, the wired five-route table, the
// identity middleware, the outbox dispatcher, the status writeback route,
// the store+handler path over HTTP, and the health-only UDS face.
//
// Run:
//
//	AGENTTEAMS_TEST_RES_DSN=... AGENTTEAMS_TEST_OPS_DSN=... \
//	go test -tags e2e -count=1 ./test/e2e/...
package e2e

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

const putResponseBody = `{"name":"e2e-w1","workerName":"e2e-w1","phase":"Running","containerManaged":true,"state":"Running","model":"m2","runtime":"qwenpaw"}`

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func waitHTTP(t *testing.T, url string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("service did not become healthy at %s", url)
}

func get(t *testing.T, url, token string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// dsnSchema extracts the database name from a MySQL DSN
// (user:pass@tcp(host:port)/dbname?params). An empty or missing name
// falls back to "ops", the historical default schema.
func dsnSchema(dsn string) string {
	slash := strings.Index(dsn, "/")
	if slash < 0 {
		return "ops"
	}
	rest := dsn[slash+1:]
	if q := strings.IndexByte(rest, '?'); q >= 0 {
		rest = rest[:q]
	}
	if rest == "" {
		return "ops"
	}
	return rest
}

func TestServiceBinaryEndToEnd(t *testing.T) {
	resDSN, opsDSN := os.Getenv("AGENTTEAMS_TEST_RES_DSN"), os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if resDSN == "" || opsDSN == "" {
		t.Skip("e2e: AGENTTEAMS_TEST_RES_DSN / AGENTTEAMS_TEST_OPS_DSN not set")
	}

	// Fake controller: token-review + provision + the public
	// PUT/DELETE the transparent proxy forwards to.
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/v1/token-review":
			_ = json.NewEncoder(w).Encode(map[string]any{"role": "admin", "username": "admin"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/provision"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/deprovision"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/execution"):
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "e2e-w1", "generation": 1, "phase": "Running"})
		case strings.HasPrefix(r.URL.Path, "/api/v1/humans"):
			name := "e2e-human"
			if r.Method == http.MethodPost {
				var req struct {
					Name string `json:"name"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.Name != "" {
					name = req.Name
				}
			} else if r.Method == http.MethodPut {
				name = strings.TrimPrefix(r.URL.Path, "/api/v1/humans/")
			}
			switch r.Method {
			case http.MethodPost, http.MethodPut:
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					w.WriteHeader(http.StatusCreated)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name": name, "displayName": "E2E Human", "phase": "Active",
					"permissionLevel": 2, "initialPassword": "one-shot",
				})
			case http.MethodDelete:
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		case strings.HasPrefix(r.URL.Path, "/api/v1/teams"):
			// R2-5a: the service proxies team writes and mirrors the
			// controller response into res.teams.
			name := "e2e-team"
			if r.Method == http.MethodPost {
				var req struct {
					Name string `json:"name"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.Name != "" {
					name = req.Name
				}
			} else if r.Method == http.MethodPut {
				name = strings.TrimPrefix(r.URL.Path, "/api/v1/teams/")
			}
			switch r.Method {
			case http.MethodPost, http.MethodPut:
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					w.WriteHeader(http.StatusCreated)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name": name, "teamName": "E2E Team", "phase": "Active",
					"workerMembers": nil, "leaderName": "",
					"leaderReady": false, "readyWorkers": 0, "totalWorkers": 0,
				})
			case http.MethodDelete:
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/workers/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(putResponseBody))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/workers/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer controller.Close()

	// Clean the business rows so the test is repeatable.
	db, err := sql.Open("mysql", resDSN)
	if err != nil {
		t.Fatalf("open res: %v", err)
	}
	defer db.Close()
	// The service writes ops-schema rows through opsqual, i.e. into the
	// schema named by the OPS DSN (which may be a fresh disposable schema,
	// not necessarily "ops"). Reference the same schema from the test.
	opsSchema := dsnSchema(opsDSN)
	for _, stmt := range []string{"DELETE FROM human_workers", "DELETE FROM human_teams", "DELETE FROM human_deletions", "DELETE FROM humans", "DELETE FROM worker_memberships", "DELETE FROM team_deletions", "DELETE FROM team_projections", "DELETE FROM teams", "DELETE FROM workers", "DELETE FROM " + opsSchema + ".outbox", "DELETE FROM " + opsSchema + ".audit_events", "DELETE FROM " + opsSchema + ".idempotency_keys"} {
		if _, err := db.Exec(stmt); err != nil {
			// A fresh CI MySQL service has an empty res schema; the service
			// binary creates these tables during its migration. Only a real
			// cleanup error should fail the test.
			if strings.Contains(err.Error(), "doesn't exist") {
				continue
			}
			t.Fatalf("clean %q: %v", stmt, err)
		}
	}

	bin := t.TempDir() + "/agentteams-service"
	build := exec.Command("go", "build", "-o", bin, "./cmd/agentteams-service")
	build.Dir = "../.." // test cwd is test/e2e; build from the module root
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		t.Fatalf("build: %v", err)
	}

	port := freePort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	udsPath := t.TempDir() + "/svc.sock"
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		"AGENTTEAMS_SERVICE_ENABLED=true",
		"AGENTTEAMS_SERVICE_LISTEN_ADDR="+addr,
		"AGENTTEAMS_SERVICE_RES_DSN="+resDSN,
		"AGENTTEAMS_SERVICE_OPS_DSN="+opsDSN,
		"AGENTTEAMS_SERVICE_CONTROLLER_URL="+controller.URL,
		"AGENTTEAMS_SERVICE_READ_THROUGH=false",
		"AGENTTEAMS_SERVICE_INTERNAL_TOKEN=test-internal",
		"AGENTTEAMS_SERVICE_LOG_LEVEL=error",
		"AGENTTEAMS_SERVICE_OUTBOX_INTERVAL=100ms",
		"AGENTTEAMS_SERVICE_SHUTDOWN_TIMEOUT=3s",
		"AGENTTEAMS_SERVICE_UDS="+udsPath,
		// This test covers the non-PowerContext service path (routes, auth,
		// outbox, health faces). PowerContext stays enabled by default in
		// production (D8), but the test binary has no PC runtime or database,
		// so opt out explicitly instead of inheriting the production defaults.
		"AGENTTEAMS_SERVICE_POWERCONTEXT_ENABLED=false",
		"AGENTTEAMS_SERVICE_POWERCONTEXT_PROXY_ENABLED=false",
	)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start service: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()

	base := "http://" + addr
	waitHTTP(t, base+"/healthz")

	resp, err := http.Get(base + "/readyz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("readyz = %v %v", resp, err)
	}
	resp.Body.Close()

	// --- UDS face is health-only --------------------------------------
	// The unix socket must serve /healthz and /readyz only. An API route
	// must answer 404 (route absent), not 401 (full mux with identity
	// middleware) - that distinguishes the health-only handler.
	udsClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Dial: func(_, _ string) (net.Conn, error) { return net.Dial("unix", udsPath) },
		},
	}
	udsUp := false
	udsDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(udsDeadline) {
		uResp, err := udsClient.Get("http://svc/healthz")
		if err == nil {
			uResp.Body.Close()
			udsUp = uResp.StatusCode == http.StatusOK
			if udsUp {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !udsUp {
		t.Fatalf("uds /healthz not ok via %s\n%s", udsPath, out.String())
	}
	udsGet := func(path string) int {
		t.Helper()
		uResp, err := udsClient.Get("http://svc" + path)
		if err != nil {
			t.Fatalf("uds GET %s: %v", path, err)
		}
		defer uResp.Body.Close()
		return uResp.StatusCode
	}
	if code := udsGet("/readyz"); code != http.StatusOK {
		t.Fatalf("uds /readyz = %d, want 200", code)
	}
	if code := udsGet("/api/v1/workers"); code != http.StatusNotFound {
		t.Fatalf("uds /api/v1/workers = %d, want 404 (health-only socket)", code)
	}

	// --- 401 without a bearer token ---------------------------------
	req, _ := http.NewRequest(http.MethodPost, base+"/api/v1/workers", strings.NewReader(`{"name":"e2e-w1"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated create = %v %v", resp, err)
	}
	resp.Body.Close()

	// --- create (native) --------------------------------------------
	req, _ = http.NewRequest(http.MethodPost, base+"/api/v1/workers", strings.NewReader(`{"name":"e2e-w1","model":"m","runtime":"qwenpaw"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer public-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	createBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s", resp.StatusCode, createBody)
	}

	// --- list (native) ----------------------------------------------
	code, body := get(t, base+"/api/v1/workers", "public-token")
	if code != http.StatusOK || !strings.Contains(body, `"e2e-w1"`) || !strings.Contains(body, `"total":1`) {
		t.Fatalf("list = %d %s", code, body)
	}

	// --- teams read-only routes (R2-2) ------------------------------
	code, body = get(t, base+"/api/v1/teams", "public-token")
	if code != http.StatusOK || !strings.Contains(body, `"teams":[]`) || !strings.Contains(body, `"total":0`) {
		t.Fatalf("teams list = %d %s", code, body)
	}
	code, body = get(t, base+"/api/v1/teams/missing", "public-token")
	if code != http.StatusNotFound || !strings.Contains(body, "not_found") {
		t.Fatalf("teams get missing = %d %s", code, body)
	}

	// Team creation validates the admin Human and workerMembers. Seed the
	// Human through the same write-through path the later human assertions
	// exercise, then remove it after the team is deleted.
	req, _ = http.NewRequest(http.MethodPost, base+"/api/v1/humans", strings.NewReader(`{"name":"e2e-human","displayName":"E2E Human","permissionLevel":2}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer public-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("human seed for team = %v %v", resp, err)
	}
	resp.Body.Close()

	// R2-5a write-through: POST/PUT/DELETE proxy to the controller, then
	// mirror the response into res.teams so the reads agree.
	req, _ = http.NewRequest(http.MethodPost, base+"/api/v1/teams", strings.NewReader(`{"name":"e2e-team","teamName":"E2E Team","admin":{"name":"e2e-human"},"workerMembers":[{"name":"e2e-w1","role":"worker"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer public-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("team create = %v %v", resp, err)
	}
	resp.Body.Close()
	code, body = get(t, base+"/api/v1/teams/e2e-team", "public-token")
	if code != http.StatusOK || !strings.Contains(body, `"teamName":"E2E Team"`) {
		t.Fatalf("team get after create = %d %s", code, body)
	}
	code, body = get(t, base+"/api/v1/teams", "public-token")
	if code != http.StatusOK || !strings.Contains(body, `"total":1`) {
		t.Fatalf("team list after create = %d %s", code, body)
	}

	req, _ = http.NewRequest(http.MethodDelete, base+"/api/v1/teams/e2e-team", nil)
	req.Header.Set("Authorization", "Bearer public-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("team delete = %v %v", resp, err)
	}
	resp.Body.Close()
	code, _ = get(t, base+"/api/v1/teams/e2e-team", "public-token")
	if code != http.StatusNotFound {
		t.Fatalf("team get after delete = %d, want 404", code)
	}

	// Remove the seed Human before the empty-projection checks below.
	req, _ = http.NewRequest(http.MethodDelete, base+"/api/v1/humans/e2e-human", nil)
	req.Header.Set("Authorization", "Bearer public-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("human cleanup after team = %v %v", resp, err)
	}
	resp.Body.Close()

	// R2-4d Human read routes (empty projection in this test).
	code, body = get(t, base+"/api/v1/humans", "public-token")
	if code != http.StatusOK || !strings.Contains(body, `"humans":[]`) || !strings.Contains(body, `"total":0`) {
		t.Fatalf("humans list = %d %s", code, body)
	}
	code, body = get(t, base+"/api/v1/humans/missing", "public-token")
	if code != http.StatusNotFound || !strings.Contains(body, "not_found") {
		t.Fatalf("humans get missing = %d %s", code, body)
	}

	// R2-5a humans write-through: create, detail keeps initialPassword, list
	// omits it, delete hides the row.
	req, _ = http.NewRequest(http.MethodPost, base+"/api/v1/humans", strings.NewReader(`{"name":"e2e-human","displayName":"E2E Human","permissionLevel":2}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer public-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("human create = %v %v", resp, err)
	}
	resp.Body.Close()
	// Service-native create leaves the Matrix identity/initial password to
	// the controller reconcile. Simulate its projection back to the service
	// before checking the detail-only credential rule.
	projection := `{"humans":[{"apiVersion":"agentteams.io/v1beta1","kind":"Human","metadata":{"name":"e2e-human","annotations":{"agentteams.io/provision-generation":"9223372036854775807"}},"spec":{"displayName":"E2E Human","permissionLevel":2},"status":{"phase":"Active","initialPassword":"one-shot"}}]}`
	req, _ = http.NewRequest(http.MethodPost, base+"/internal/v1/resources/import", strings.NewReader(projection))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-internal")
	req.Header.Set("X-AT-Timestamp", time.Now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", "e2e-human-projection")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("human projection = %v %v", resp, err)
	}
	resp.Body.Close()
	code, body = get(t, base+"/api/v1/humans/e2e-human", "public-token")
	if code != http.StatusOK || !strings.Contains(body, `"initialPassword":"one-shot"`) {
		t.Fatalf("human get after create = %d %s", code, body)
	}
	code, body = get(t, base+"/api/v1/humans", "public-token")
	if code != http.StatusOK || !strings.Contains(body, "e2e-human") || strings.Contains(body, "initialPassword") {
		t.Fatalf("human list after create = %d %s", code, body)
	}
	req, _ = http.NewRequest(http.MethodDelete, base+"/api/v1/humans/e2e-human", nil)
	req.Header.Set("Authorization", "Bearer public-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("human delete = %v %v", resp, err)
	}
	resp.Body.Close()
	code, _ = get(t, base+"/api/v1/humans/e2e-human", "public-token")
	if code != http.StatusNotFound {
		t.Fatalf("human get after delete = %d, want 404", code)
	}

	// --- outbox dispatcher delivered provision -----------------------
	deadline := time.Now().Add(10 * time.Second)
	for {
		var status string
		err := db.QueryRow("SELECT status FROM " + opsSchema + ".outbox WHERE worker_name='e2e-w1' AND event_type='provision'").Scan(&status)
		if err == nil && status == "published" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("provision event not published (status=%q err=%v)\n%s", status, err, out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// --- PUT goes through the native Worker patch path ---------------
	// The service owns the row; the fake controller response must not
	// overwrite untouched fields such as model.
	req, _ = http.NewRequest(http.MethodPut, base+"/api/v1/workers/e2e-w1", strings.NewReader(`{"soul":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer public-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	putBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(putBody), `"soul":"x"`) {
		t.Fatalf("put = %d %s", resp.StatusCode, putBody)
	}
	code, body = get(t, base+"/api/v1/workers/e2e-w1", "public-token")
	if code != http.StatusOK || !strings.Contains(body, `"soul":"x"`) || !strings.Contains(body, `"model":"m"`) {
		t.Fatalf("native patch not visible: %d %s", code, body)
	}

	// --- status writeback through the internal auth ------------------
	statusBody := `{"workers":[{"name":"e2e-w1","generation":99,"phase":"Running","containerState":"running"}]}`
	req, _ = http.NewRequest(http.MethodPost, base+"/internal/v1/workers/status", strings.NewReader(statusBody))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status without internal auth = %v %v", resp, err)
	}
	resp.Body.Close()

	req, _ = http.NewRequest(http.MethodPost, base+"/internal/v1/workers/status", strings.NewReader(statusBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-internal")
	req.Header.Set("X-AT-Timestamp", time.Now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", "e2e-status-1")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	statusResp, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(statusResp), `"updated":1`) {
		t.Fatalf("status = %d %s", resp.StatusCode, statusResp)
	}

	// --- DELETE through the transparent proxy (204 -> soft delete) ---
	req, _ = http.NewRequest(http.MethodDelete, base+"/api/v1/workers/e2e-w1", nil)
	req.Header.Set("Authorization", "Bearer public-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete = %d", resp.StatusCode)
	}
	if code, _ := get(t, base+"/api/v1/workers/e2e-w1", "public-token"); code != http.StatusNotFound {
		t.Fatalf("get after delete = %d, want 404", code)
	}

	// --- graceful shutdown: SIGTERM -> exit 0 ------------------------
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("service exit: %v\n%s", err, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("service did not exit after SIGTERM\n%s", out.String())
	}
}
