package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// packagesTestUpstream records the proxied call and replays a canned
// response (one worker's pi management surface).
type packagesTestUpstream struct {
	method, path, authHeader, body string
	dialed                        bool
	status                        int
	response                      string
}

func (u *packagesTestUpstream) server(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.dialed = true
		u.method = r.Method
		u.path = r.URL.Path
		u.authHeader = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		u.body = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(u.status)
		_, _ = w.Write([]byte(u.response))
	}))
	t.Cleanup(ts.Close)
	return ts
}

// piCheckpointWorker builds a Worker CR with runtime=pi (the package
// surface is pi-only; checkpointWorker leaves the runtime empty, which
// the runtime guard rejects).
func piCheckpointWorker(name string) *v1beta1.Worker {
	w := checkpointWorker(name)
	w.Spec.Runtime = "pi"
	return w
}

// piTeamWithWorkers builds a Team plus its pi-runtime Worker CRs.
func piTeamWithWorkers(name string, workers ...string) []runtime.Object {
	objs := make([]runtime.Object, 0, len(workers)+1)
	objs = append(objs, checkpointTeam(name, workers...))
	for _, w := range workers {
		objs = append(objs, piCheckpointWorker(w))
	}
	return objs
}

// newTestWorkerPackagesProxy builds the proxy over a fake K8s client
// (given teams and workers) whose worker URL points at the given httptest
// server (mimicking one worker's pi management surface). keyErr simulates
// the credential store failing; keyVal is the resolved gateway key.
func newTestWorkerPackagesProxy(t *testing.T, kubeMode, action string, ts *httptest.Server, keyErr error, keyVal string, objs ...runtime.Object) *workerPackagesProxy {
	t.Helper()
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithRuntimeObjects(objs...).Build()
	p := &workerPackagesProxy{
		rh:              NewResourceHandler(k8s, "default", nil, "", nil),
		kubeMode:        kubeMode,
		containerPrefix: "agentteams-worker-",
		http:            &http.Client{},
		action:          action,
	}
	if ts != nil {
		p.workerBaseURL = func(string, map[string]string) string { return ts.URL }
	} else {
		p.workerBaseURL = p.defaultWorkerBaseURL
	}
	p.gatewayKey = func(ctx context.Context, name string) (string, error) {
		if keyErr != nil {
			return "", keyErr
		}
		return keyVal, nil
	}
	return p
}

// packagesRequest builds a request with the path value the mux would set
// (name) and the action body, so handler validation — not URL parsing —
// is what gets tested.
func packagesRequest(name, action, body string) *http.Request {
	path := "/api/v1/workers/placeholder/packages"
	if action != "" {
		path = "/api/v1/workers/placeholder/packages/" + action
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.SetPathValue("name", name)
		return req
	}
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.SetPathValue("name", name)
	return req
}

const packagesReadPayload = `{"ok":true,"runtime":"pi","packages":[{"id":"teamharness-pi","name":"teamharness-pi","origin":"baked-in","source":"/opt/agentteams/extensions/teamharness-pi"}]}`

// TestWorkerPackages_Read200_PassThrough: a reader gets the worker's
// stack view VERBATIM (pinned contract of our own image — no projection,
// unlike the qwenpaw plugin registry), and the dial carries the worker's
// own gateway key as Bearer.
func TestWorkerPackages_Read200_PassThrough(t *testing.T) {
	u := &packagesTestUpstream{status: http.StatusOK, response: packagesReadPayload}
	p := newTestWorkerPackagesProxy(t, "embedded", "", u.server(t), nil, "test-gateway-key", piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(packagesRequest("daily-carol", "", "")))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != packagesReadPayload {
		t.Fatalf("body:\n got %s\nwant %s", rec.Body.String(), packagesReadPayload)
	}
	if u.method != http.MethodGet || u.path != "/v1/packages" {
		t.Fatalf("upstream=%s %s, want GET /v1/packages", u.method, u.path)
	}
	if u.authHeader != "Bearer test-gateway-key" {
		t.Fatalf("upstream auth=%q, want the worker gateway key as Bearer", u.authHeader)
	}
}

// TestWorkerPackages_ReadUpstreamNon200_Uniform502: any non-200 upstream
// status is a uniform echo-free 502 (same discipline as the plugin
// registry read side).
func TestWorkerPackages_ReadUpstreamNon200_Uniform502(t *testing.T) {
	u := &packagesTestUpstream{status: http.StatusBadGateway, response: `{"ok":false,"error":"boom"}`}
	p := newTestWorkerPackagesProxy(t, "embedded", "", u.server(t), nil, "test-gateway-key", piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(packagesRequest("daily-carol", "", "")))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d, want uniform 502", rec.Code)
	}
	if containsAll(rec.Body.String(), "boom") {
		t.Fatalf("body=%s, upstream body must not be echoed", rec.Body.String())
	}
}

// TestWorkerPackages_ReadMalformed200_502: a 200 body that is not a JSON
// object is refused 502 (never passed through).
func TestWorkerPackages_ReadMalformed200_502(t *testing.T) {
	u := &packagesTestUpstream{status: http.StatusOK, response: `["not","an","object"]`}
	p := newTestWorkerPackagesProxy(t, "embedded", "", u.server(t), nil, "test-gateway-key", piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(packagesRequest("daily-carol", "", "")))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d, want 502 for malformed upstream JSON", rec.Code)
	}
}

// TestWorkerPackages_RuntimeGuard400: a non-pi worker is rejected 400 and
// the worker upstream is never dialed (the package surface is
// pi-specific).
func TestWorkerPackages_RuntimeGuard400(t *testing.T) {
	u := &packagesTestUpstream{status: http.StatusOK, response: packagesReadPayload}
	w := checkpointWorker("qp-worker")
	w.Spec.Runtime = "qwenpaw"
	p := newTestWorkerPackagesProxy(t, "embedded", "", u.server(t), nil, "test-gateway-key",
		checkpointTeam("team-a", "qp-worker"), w)
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(packagesRequest("qp-worker", "", "")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want 400 for non-pi worker", rec.Code)
	}
	if !containsAll(rec.Body.String(), "only supported for pi workers") {
		t.Fatalf("body=%s, want pi-specific message", rec.Body.String())
	}
	if u.dialed {
		t.Fatal("non-pi worker must not be dialed")
	}
}

// TestWorkerPackages_KubeMode503: in kube mode the route answers 503 for
// a worker that does not even exist in the client — the embedded-mode
// gate runs BEFORE any worker lookup (uniform, so worker existence cannot
// be probed).
func TestWorkerPackages_KubeMode503(t *testing.T) {
	p := newTestWorkerPackagesProxy(t, "k8s", "", nil, nil, "test-gateway-key", piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(packagesRequest("ghost-worker", "", "")))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503 in kube mode (404 would mean the lookup ran first)", rec.Code)
	}
}

// TestWorkerPackages_UnknownWorker404: an unknown worker hides as 404 (W8).
func TestWorkerPackages_UnknownWorker404(t *testing.T) {
	p := newTestWorkerPackagesProxy(t, "embedded", "", nil, nil, "test-gateway-key", piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(packagesRequest("ghost-worker", "", "")))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want 404 for unknown worker", rec.Code)
	}
}

// TestWorkerPackages_CrossTeam404: an out-of-scope caller (team leader or
// L2 human of another team) sees 404 — worker existence is not probeable
// (W8), and the worker is never dialed.
func TestWorkerPackages_CrossTeam404(t *testing.T) {
	u := &packagesTestUpstream{status: http.StatusOK, response: packagesReadPayload}
	p := newTestWorkerPackagesProxy(t, "embedded", "", u.server(t), nil, "test-gateway-key", piTeamWithWorkers("alpha-team", "daily-carol")...)
	for _, caller := range []*authpkg.CallerIdentity{
		{Role: authpkg.RoleTeamLeader, Username: "beta-lead", Team: "beta-team"},
		{Role: authpkg.RoleHuman, Username: "bob", Teams: []string{"beta-team"}},
	} {
		rec := httptest.NewRecorder()
		p.serve(rec, withCaller(packagesRequest("daily-carol", "", ""), caller))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("role=%s status=%d, want 404 for cross-team access (W8)", caller.Role, rec.Code)
		}
	}
	if u.dialed {
		t.Fatal("cross-team read must not dial the worker")
	}
}

// TestWorkerPackages_L3ReadLeg: an L3 (worker-scoped) human may read
// exactly their assigned workers' package stacks; any other worker hides
// as 404 (the channels proxy's read boundary).
func TestWorkerPackages_L3ReadLeg(t *testing.T) {
	u := &packagesTestUpstream{status: http.StatusOK, response: packagesReadPayload}
	p := newTestWorkerPackagesProxy(t, "embedded", "", u.server(t), nil, "test-gateway-key", piTeamWithWorkers("team-a", "daily-carol", "other-worker")...)

	assigned := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "viewer", AccessibleWorkers: []string{"daily-carol"}}
	rec := httptest.NewRecorder()
	p.serve(rec, withCaller(packagesRequest("daily-carol", "", ""), assigned))
	if rec.Code != http.StatusOK {
		t.Fatalf("assigned L3 status=%d, want 200", rec.Code)
	}

	rec2 := httptest.NewRecorder()
	p.serve(rec2, withCaller(packagesRequest("other-worker", "", ""), assigned))
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("unassigned L3 status=%d, want 404", rec2.Code)
	}
}

// TestWorkerPackages_CredentialUnavailable503: when the gateway key cannot
// be resolved the route answers 503 WITHOUT dialing the worker (uniform,
// echo-free — never which credential or why).
func TestWorkerPackages_CredentialUnavailable503(t *testing.T) {
	u := &packagesTestUpstream{status: http.StatusOK, response: packagesReadPayload}
	p := newTestWorkerPackagesProxy(t, "embedded", "", u.server(t), errors.New("no credential"), "", piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(packagesRequest("daily-carol", "", "")))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d, want 503", rec.Code)
	}
	if !containsAll(rec.Body.String(), "credential unavailable") {
		t.Fatalf("body=%s, want the credential message", rec.Body.String())
	}
	if u.dialed {
		t.Fatal("credential failure must not dial the worker")
	}
}

// TestWorkerPackages_InstallForwardsBody: an install with a source
// forwards the body verbatim to POST /v1/packages/install and passes the
// worker response through (pinned contract).
func TestWorkerPackages_InstallForwardsBody(t *testing.T) {
	const want = `{"ok":true,"action":"install","source":"npm:@agentteams/probe","restarted":2,"output":"added"}`
	u := &packagesTestUpstream{status: http.StatusOK, response: want}
	p := newTestWorkerPackagesProxy(t, "embedded", "install", u.server(t), nil, "test-gateway-key", piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(packagesRequest("daily-carol", "install", `{"source":"npm:@agentteams/probe"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != want {
		t.Fatalf("body:\n got %s\nwant %s", rec.Body.String(), want)
	}
	if u.method != http.MethodPost || u.path != "/v1/packages/install" {
		t.Fatalf("upstream=%s %s, want POST /v1/packages/install", u.method, u.path)
	}
	if u.body != `{"source":"npm:@agentteams/probe"}` {
		t.Fatalf("forwarded body=%q, want the original body", u.body)
	}
}

// TestWorkerPackages_InstallMissingSource400: an install without a
// non-empty source is refused 400 controller-side and the worker is never
// dialed.
func TestWorkerPackages_InstallMissingSource400(t *testing.T) {
	u := &packagesTestUpstream{status: http.StatusOK, response: `{"ok":true}`}
	p := newTestWorkerPackagesProxy(t, "embedded", "install", u.server(t), nil, "test-gateway-key", piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(packagesRequest("daily-carol", "install", `{"source":""}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want 400 for missing source", rec.Code)
	}
	if !containsAll(rec.Body.String(), "source is required") {
		t.Fatalf("body=%s, want the source message", rec.Body.String())
	}
	if u.dialed {
		t.Fatal("missing source must not dial the worker")
	}
}

// TestWorkerPackages_EnableForwardsBody: an enable with a source
// forwards the body verbatim to POST /v1/packages/enable and passes the
// worker response through (pinned contract).
func TestWorkerPackages_EnableForwardsBody(t *testing.T) {
	const want = `{"ok":true,"action":"enable","source":"npm:@agentteams/probe","restarted":1,"output":""}`
	u := &packagesTestUpstream{status: http.StatusOK, response: want}
	p := newTestWorkerPackagesProxy(t, "embedded", "enable", u.server(t), nil, "test-gateway-key", piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(packagesRequest("daily-carol", "enable", `{"source":"npm:@agentteams/probe"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != want {
		t.Fatalf("body:\n got %s\nwant %s", rec.Body.String(), want)
	}
	if u.method != http.MethodPost || u.path != "/v1/packages/enable" {
		t.Fatalf("upstream=%s %s, want POST /v1/packages/enable", u.method, u.path)
	}
	if u.body != `{"source":"npm:@agentteams/probe"}` {
		t.Fatalf("forwarded body=%q, want the original body", u.body)
	}
}

// TestWorkerPackages_DisableMissingSource400: a disable without a
// non-empty source is refused 400 controller-side and the worker is never
// dialed.
func TestWorkerPackages_DisableMissingSource400(t *testing.T) {
	u := &packagesTestUpstream{status: http.StatusOK, response: `{"ok":true}`}
	p := newTestWorkerPackagesProxy(t, "embedded", "disable", u.server(t), nil, "test-gateway-key", piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(packagesRequest("daily-carol", "disable", `{"source":""}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want 400 for missing source", rec.Code)
	}
	if !containsAll(rec.Body.String(), "source is required") {
		t.Fatalf("body=%s, want the source message", rec.Body.String())
	}
	if u.dialed {
		t.Fatal("missing source must not dial the worker")
	}
}

// TestWorkerPackages_RemoveUpstream403_PassThrough: the worker's own 403
// source_not_allowed passes through status AND body verbatim (the pinned
// worker contract is meaningful and lossless).
func TestWorkerPackages_RemoveUpstream403_PassThrough(t *testing.T) {
	const want = `{"ok":false,"error":"source_not_allowed","source":"https://evil.example/pkg"}`
	u := &packagesTestUpstream{status: http.StatusForbidden, response: want}
	p := newTestWorkerPackagesProxy(t, "embedded", "remove", u.server(t), nil, "test-gateway-key", piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(packagesRequest("daily-carol", "remove", `{"source":"https://evil.example/pkg"}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d, want the worker's 403 passed through", rec.Code)
	}
	if rec.Body.String() != want {
		t.Fatalf("body:\n got %s\nwant %s", rec.Body.String(), want)
	}
}

// TestWorkerPackages_UpdateForwardsEmptyObject: update takes no source;
// an empty request body becomes the empty object the worker contract
// expects.
func TestWorkerPackages_UpdateForwardsEmptyObject(t *testing.T) {
	u := &packagesTestUpstream{status: http.StatusOK, response: `{"ok":true,"action":"update","restarted":1}`}
	p := newTestWorkerPackagesProxy(t, "embedded", "update", u.server(t), nil, "test-gateway-key", piTeamWithWorkers("team-a", "daily-carol")...)
	req := packagesRequest("daily-carol", "update", "")
	req.Body = io.NopCloser(strings.NewReader(""))
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(req))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if u.path != "/v1/packages/update" {
		t.Fatalf("upstream path=%q, want /v1/packages/update", u.path)
	}
	if u.body != "{}" {
		t.Fatalf("forwarded body=%q, want the empty object", u.body)
	}
}

// TestWorkerPackages_ReadOverCap_502: a 200 body one byte over the cap is
// refused 502 (never truncated and returned as success).
func TestWorkerPackages_ReadOverCap_502(t *testing.T) {
	payload := `{"packages":[{"id":"` + strings.Repeat("a", workerPackagesBodyCap-20) + `"}]}`
	if len(payload) < workerPackagesBodyCap+1 {
		t.Fatalf("test payload len=%d, want >= %d", len(payload), workerPackagesBodyCap+1)
	}
	u := &packagesTestUpstream{status: http.StatusOK, response: payload}
	p := newTestWorkerPackagesProxy(t, "embedded", "", u.server(t), nil, "test-gateway-key", piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	p.serve(rec, adminCaller(packagesRequest("daily-carol", "", "")))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d, want 502 for a body over the cap", rec.Code)
	}
}