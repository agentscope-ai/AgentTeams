package main

// MFGraph host proxy wiring test (MFGraph M1.0a W4).
//
// A fake module process (this test binary in helper mode) speaks the module
// UDS protocol: it requires the kernel-injected internal token and claims
// headers, emulates the module's project-containment 404 and /api/v1 404
// behavior, and serves a small upload/download. The test mounts the proxy
// through the same bearer + verified-claims guard main.go uses, so it covers
// the request path a controller-gateway call takes:
//
//	client -> BearerGuard -> ClaimsVerifier -> internal mux
//	       -> supervisor proxy (strip client identity/token) -> inject
//	       verified claims + X-Atf-Internal-Token -> module UDS.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/mfgraph"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/supervisor"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

const (
	proxyInternalToken = "host-internal-token"
	proxyClaimsSecret  = "test-claims-secret"
	proxyModuleToken   = "module-internal-token"
)

func proxyHelperMarker() bool {
	for _, arg := range os.Args {
		if arg == "mfgraph-proxy-helper" {
			return true
		}
	}
	return false
}

// TestMFGraphProxyHelperModule is the fake module process used by the proxy
// test. It is skipped unless spawned with the marker argument.
func TestMFGraphProxyHelperModule(t *testing.T) {
	socket := os.Getenv("MODULE_SOCKET")
	if socket == "" || !proxyHelperMarker() {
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
	mux.HandleFunc("/internal/v1/mfgraph/workspaces/ws1", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Atf-Internal-Token") != proxyModuleToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-Atf-Actor") == "" || r.Header.Get("X-Atf-Project") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-Atf-Project") != "proj-a" {
			w.WriteHeader(http.StatusNotFound) // cross-project == not found
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"workspace_id": "ws1",
			"actor":        r.Header.Get("X-Atf-Actor"),
			"actor_type":   r.Header.Get("X-Atf-Actor-Type"),
			"project":      r.Header.Get("X-Atf-Project"),
			"internal":     r.Header.Get("X-Atf-Internal-Token"),
			"client_token": r.Header.Get("X-Atf-Client-Token"),
			"request_id":   r.Header.Get("X-Request-Id"),
		})
	})
	mux.HandleFunc("/internal/v1/mfgraph/objects/ws1", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Atf-Internal-Token") != proxyModuleToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"hash": "sha256:" + hex.EncodeToString(sum[:])})
	})
	mux.HandleFunc("/internal/v1/mfgraph/snapshots/s1/file", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Atf-Internal-Token") != proxyModuleToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("hello"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/api/v1") || r.URL.Path == "/internal/v1/mfgraph/projects" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	<-sig
	_ = srv.Close()
}

func testProxyLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// startFakeModule starts the fake module under the kernel supervisor and
// returns the runtime bound to it.
func startFakeModule(t *testing.T) *mfgraph.Runtime {
	t.Helper()
	dir, err := os.MkdirTemp("", "mfproxy")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "mfgraph.sock")
	sup := supervisor.New(testProxyLogger())
	spec := supervisor.Spec{
		ID: mfgraph.ModuleID, SocketPath: socket,
		Command:      []string{os.Args[0], "-test.run=TestMFGraphProxyHelperModule", "--", "mfgraph-proxy-helper"},
		Env:          []string{"MODULE_SOCKET=" + socket, "MODULE_INTERNAL_TOKEN=" + proxyModuleToken},
		ReadyTimeout: 10 * time.Second, StopTimeout: 5 * time.Second, MaxRestarts: 3,
		BackoffBase: 50 * time.Millisecond, BackoffCap: time.Second,
	}
	if err := sup.Start(t.Context(), spec); err != nil {
		sup.Shutdown()
		t.Fatalf("start fake module: %v", err)
	}
	t.Cleanup(sup.Shutdown)
	rt := mfgraph.NewRuntime(nil, mfgraph.Config{InternalToken: proxyModuleToken, Socket: socket}, sup, testProxyLogger())
	t.Cleanup(rt.Shutdown)
	return rt
}

// proxyServer mounts the W4 proxy behind the same bearer + claims guards as
// the kernel internal mux.
func proxyServer(t *testing.T, rt *mfgraph.Runtime) *httptest.Server {
	t.Helper()
	return proxyServerWithLimits(t, rt, supervisor.ProxyLimits{})
}

func proxyServerWithLimits(t *testing.T, rt *mfgraph.Runtime, limits supervisor.ProxyLimits) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mountMFGraphInternal(mux, rt, limits)
	verifier := &task.ClaimsVerifier{Audience: "agentteams-service", Secret: proxyClaimsSecret}
	handler := task.BearerGuard(proxyInternalToken, verifier.Middleware(mux))
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func signedClaimsRequest(t *testing.T, method, url string, body io.Reader) *http.Request {
	t.Helper()
	return signedClaimsRequestFor(t, method, url, body, "proj-a")
}

func signedClaimsRequestFor(t *testing.T, method, url string, body io.Reader, project string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	issued := time.Now().Unix()
	c := task.ClaimsV1{
		Audience: "agentteams-service", ActorType: "worker", ActorID: "w1",
		ProjectUID: project, RequestID: "req-" + fmt.Sprint(time.Now().UnixNano()),
		TraceID: "trace-1", TokenJTI: fmt.Sprintf("jti-%d", time.Now().UnixNano()), IssuedAt: issued,
	}
	req.Header.Set("Authorization", "Bearer "+proxyInternalToken)
	req.Header.Set("X-Atf-Audience", c.Audience)
	req.Header.Set("X-Atf-Actor-Type", c.ActorType)
	req.Header.Set("X-Atf-Actor", c.ActorID)
	req.Header.Set("X-Atf-Project", c.ProjectUID)
	req.Header.Set("X-Request-Id", c.RequestID)
	req.Header.Set("X-Trace-Id", c.TraceID)
	req.Header.Set("X-Atf-Token-Jti", c.TokenJTI)
	req.Header.Set("X-Atf-Issued-At", fmt.Sprint(c.IssuedAt))
	req.Header.Set("X-Atf-Signature", task.SignV1(proxyClaimsSecret, c))
	return req
}

func doRequest(t *testing.T, req *http.Request) (int, []byte) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request %s %s: %v", req.Method, req.URL, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

// TestMFGraphProxyGuardsAndClaims covers W4: 401 without the internal bearer,
// 401 without verified claims, and claims/token injection on success (client
// supplied identity/token headers are stripped by the supervisor).
func TestMFGraphProxyGuardsAndClaims(t *testing.T) {
	rt := startFakeModule(t)
	srv := proxyServer(t, rt)
	url := srv.URL + "/internal/v1/mfgraph/workspaces/ws1"

	// No bearer token.
	noTokenReq, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	code, _ := doRequest(t, noTokenReq)
	if code != http.StatusUnauthorized {
		t.Fatalf("no token status = %d, want 401", code)
	}
	// Bearer but no claims.
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+proxyInternalToken)
	if code, _ := doRequest(t, req); code != http.StatusUnauthorized {
		t.Fatalf("no claims status = %d, want 401", code)
	}
	// Bad claims signature.
	req = signedClaimsRequest(t, http.MethodGet, url, nil)
	req.Header.Set("X-Atf-Signature", "deadbeef")
	if code, _ := doRequest(t, req); code != http.StatusUnauthorized {
		t.Fatalf("bad claims status = %d, want 401", code)
	}
	// Verified claims: client-supplied identity/token headers are replaced by
	// the kernel-verified versions.
	req = signedClaimsRequest(t, http.MethodGet, url, nil)
	// A client cannot make up claims (the signature covers them), but it can
	// try to spoof the module token; the supervisor strips it before inject.
	req.Header.Set("X-Atf-Internal-Token", "evil-token")
	code, body := doRequest(t, req)
	if code != http.StatusOK {
		t.Fatalf("verified claims status = %d body=%s", code, body)
	}
	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode: %v (%s)", err, body)
	}
	if got["actor"] != "w1" || got["actor_type"] != "worker" || got["project"] != "proj-a" {
		t.Fatalf("injected claims = %+v", got)
	}
	if got["internal"] != proxyModuleToken {
		t.Fatalf("module token = %q, want %q (client token must be overwritten)", got["internal"], proxyModuleToken)
	}
	if got["request_id"] == "" {
		t.Fatalf("request id not forwarded: %+v", got)
	}
}

// TestMFGraphProxyStatusPassthrough covers the module semantics the host must
// not rewrite: cross-project resources are 404 and the old /api/v1 prefix is
// 404 through the proxy.
func TestMFGraphProxyStatusPassthrough(t *testing.T) {
	rt := startFakeModule(t)
	srv := proxyServer(t, rt)

	// Same verified claims but project proj-b: the module's project-containment
	// check returns 404 (the host must not turn it into 403 or retry elsewhere).
	req := signedClaimsRequestFor(t, http.MethodGet, srv.URL+"/internal/v1/mfgraph/workspaces/ws1", nil, "proj-b")
	if code, _ := doRequest(t, req); code != http.StatusNotFound {
		t.Fatalf("cross-project status = %d, want 404", code)
	}
	// /api/v1 style path under the module prefix is 404.
	if code, _ := doRequest(t, signedClaimsRequest(t, http.MethodGet, srv.URL+"/internal/v1/mfgraph/api/v1/workspaces/ws1", nil)); code != http.StatusNotFound {
		t.Fatalf("api/v1 status = %d, want 404", code)
	}
}

// TestMFGraphProxySmallUploadDownload covers the W4 walk-through: a small
// upload through the host proxy (default 8 MiB limit) and a download.
func TestMFGraphProxySmallUploadDownload(t *testing.T) {
	rt := startFakeModule(t)
	srv := proxyServer(t, rt)
	payload := []byte("hello")
	req := signedClaimsRequest(t, http.MethodPut, srv.URL+"/internal/v1/mfgraph/objects/ws1", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/octet-stream")
	code, body := doRequest(t, req)
	if code != http.StatusCreated {
		t.Fatalf("upload status = %d body=%s", code, body)
	}
	var out map[string]string
	_ = json.Unmarshal(body, &out)
	want := sha256.Sum256(payload)
	if out["hash"] != "sha256:"+hex.EncodeToString(want[:]) {
		t.Fatalf("upload hash = %q", out["hash"])
	}
	code, body = doRequest(t, signedClaimsRequest(t, http.MethodGet, srv.URL+"/internal/v1/mfgraph/snapshots/s1/file?path=f.txt", nil))
	if code != http.StatusOK || string(body) != "hello" {
		t.Fatalf("download = %d %q", code, body)
	}
}

// TestModulesStatusHandlerListsSupervisedMfgraph covers the W3 exit
// (/internal/v1/modules shows the supervised process).
func TestModulesStatusHandlerListsSupervisedMfgraph(t *testing.T) {
	rt := startFakeModule(t)
	rec := httptest.NewRecorder()
	rt.Supervisor().StatusHandler()(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/modules", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status handler = %d", rec.Code)
	}
	var body struct {
		Modules []supervisor.Status `json:"modules"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Modules) != 1 || body.Modules[0].ID != mfgraph.ModuleID || body.Modules[0].State != supervisor.StateHealthy {
		t.Fatalf("modules = %+v", body.Modules)
	}
}

// TestMFGraphProxyRouteBodyCap covers the explicit upload-route body cap: the
// historical 8 MiB default still refuses a larger body, while a configured
// /objects/ route cap lets it through. This is the proxy half of the 1 GiB
// upload path (the HTTP face exemption is tested in the httpapi package).
func TestMFGraphProxyRouteBodyCap(t *testing.T) {
	rt := startFakeModule(t)
	payload := bytes.Repeat([]byte("x"), 9<<20)

	plain := proxyServer(t, rt)
	req := signedClaimsRequest(t, http.MethodPut, plain.URL+"/internal/v1/mfgraph/objects/ws1", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/octet-stream")
	if code, _ := doRequest(t, req); code != http.StatusServiceUnavailable {
		t.Fatalf("default 8 MiB cap: status = %d, want 503", code)
	}

	limited := proxyServerWithLimits(t, rt, supervisor.ProxyLimits{
		RouteMaxBody: map[string]int64{"/internal/v1/mfgraph/objects/": 1 << 30},
	})
	req = signedClaimsRequest(t, http.MethodPut, limited.URL+"/internal/v1/mfgraph/objects/ws1", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/octet-stream")
	code, body := doRequest(t, req)
	if code != http.StatusCreated {
		t.Fatalf("configured route cap: status = %d body=%s", code, body)
	}
	var out map[string]string
	_ = json.Unmarshal(body, &out)
	want := sha256.Sum256(payload)
	if out["hash"] != "sha256:"+hex.EncodeToString(want[:]) {
		t.Fatalf("upload hash = %q", out["hash"])
	}
}
