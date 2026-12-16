package gateway

// Ops face tests (design 1412-02 §4.3, round-732). The two v1 routes are
// L1-only: GET /internal/v1/mem/ops/backends (backend status + PC module
// manifest facts + live PC capabilities) and GET /internal/v1/mem/ops/
// anchors/{anchor} (registered row + newest done export job + stale).
// Non-L1 actors (worker, team_leader, non-privileged human) get 403
// forbidden even for their own anchor.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/meta"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// opsStubBackend wraps stubBackend with the optional ops provider seams.
type opsStubBackend struct {
	*stubBackend
	module    ModuleInfo
	hasModule bool
	caps      json.RawMessage
	capsErr   error
}

func (b *opsStubBackend) ModuleInfo() (ModuleInfo, bool) { return b.module, b.hasModule }
func (b *opsStubBackend) PCCapabilities(context.Context) (json.RawMessage, error) {
	if b.capsErr != nil {
		return nil, b.capsErr
	}
	return b.caps, nil
}

// --- GET /ops/backends ------------------------------------------------

func TestOpsBackendsL1(t *testing.T) {
	// The plain stub does not implement the provider seams: module and
	// capabilities stay null, backend status is still reported.
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), newFakeExportJobs(), newFakeUploader())
	rec := serve(t, gw, http.MethodGet, Prefix+"/ops/backends", "", managerActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	backend, _ := env["backend"].(map[string]any)
	if backend == nil || backend["kind"] != "stub" {
		t.Fatalf("backend part missing: %v", env["backend"])
	}
	if env["module"] != nil {
		t.Fatalf("module must be null for a backend without the seam, got %v", env["module"])
	}
	if env["capabilities"] != nil {
		t.Fatalf("capabilities must be null for a backend without the seam, got %v", env["capabilities"])
	}
}

func TestOpsUpgradeCheckL1(t *testing.T) {
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), newFakeExportJobs(), newFakeUploader())
	rec := serve(t, gw, http.MethodPost, Prefix+"/ops/upgrade-check", "", managerActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	checks, _ := env["checks"].([]any)
	if len(checks) == 0 {
		t.Fatalf("checks missing: %v", env)
	}
	if _, ok := env["ok"].(bool); !ok {
		t.Fatalf("ok missing or not bool: %v", env["ok"])
	}
}

func TestOpsUpgradeCheckForbiddenNonL1(t *testing.T) {
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), newFakeExportJobs(), newFakeUploader())
	rec := serve(t, gw, http.MethodPost, Prefix+"/ops/upgrade-check", "", workerActor(), true)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403: %s", rec.Code, rec.Body.String())
	}
}

func TestOpsBackendsL1WithProviders(t *testing.T) {
	caps := json.RawMessage(`{"search_modes":["auto","fts"],"artifact_families":["memory"]}`)
	b := &opsStubBackend{
		stubBackend: &stubBackend{},
		module: ModuleInfo{ID: "powercontext", Version: "9.9.9", SourceCommit: "deadbeef",
			ArtifactSHA256: "abc123", ProtocolVersion: "1", Transport: "uds", DBSchema: "mem"},
		hasModule: true,
		caps:      caps,
	}
	gw := newExportTestServer(t, b, allowedRegistry(), newFakeExportJobs(), newFakeUploader())
	// Privileged human (Human attestation) is L1 too. The X-Atf-Human
	// header is signature-bound in the v2 canonical, so it is set on the
	// request and signed here (the shared serve() helper predates it).
	mux := http.NewServeMux()
	gw.Mount(testMounter{mux})
	req := httptest.NewRequest(http.MethodGet, Prefix+"/ops/backends", strings.NewReader(""))
	req.Header.Set("Authorization", "Bearer "+testBearer)
	c := task.Claims{ActorType: "human", ActorID: "alice", TeamID: "t-1",
		RequestID: "req-1", TraceID: "trace-1", TokenJTI: "jti-1",
		IssuedAt: testNow.Unix(), Human: true}
	req.Header.Set("X-Atf-Actor-Type", c.ActorType)
	req.Header.Set("X-Atf-Actor", c.ActorID)
	req.Header.Set("X-Atf-Team", c.TeamID)
	req.Header.Set("X-Atf-Human", "1")
	req.Header.Set("X-Request-Id", c.RequestID)
	req.Header.Set("X-Trace-Id", c.TraceID)
	req.Header.Set("X-Atf-Token-Jti", c.TokenJTI)
	req.Header.Set("X-Atf-Issued-At", strconv.FormatInt(c.IssuedAt, 10))
	req.Header.Set("X-Atf-Signature", task.Sign(testSecret, c))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	module, _ := env["module"].(map[string]any)
	if module == nil || module["version"] != "9.9.9" || module["source_commit"] != "deadbeef" {
		t.Fatalf("module part wrong: %v", env["module"])
	}
	raw, ok := env["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities payload must pass through raw: %v", env["capabilities"])
	}
	modes, _ := raw["search_modes"].([]any)
	if len(modes) != 2 || modes[0] != "auto" || modes[1] != "fts" {
		t.Fatalf("search_modes = %v", raw["search_modes"])
	}
}

func TestOpsBackendsCapabilitiesProbeErrorStaysNull(t *testing.T) {
	b := &opsStubBackend{
		stubBackend: &stubBackend{},
		capsErr:     ErrUpstreamUnavailable,
	}
	gw := newExportTestServer(t, b, allowedRegistry(), newFakeExportJobs(), newFakeUploader())
	rec := serve(t, gw, http.MethodGet, Prefix+"/ops/backends", "", managerActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (capabilities=null, backend still reported): %s",
			rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["capabilities"] != nil {
		t.Fatalf("capabilities must be null on probe failure, got %v", env["capabilities"])
	}
}

func TestOpsBackendsForbiddenNonL1(t *testing.T) {
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), newFakeExportJobs(), newFakeUploader())
	for name, actor := range map[string]Actor{
		"worker":      workerActor(),
		"team_leader": leaderActor(),
		"human_l2":    humanActor(), // non-privileged human: Human flag unset
	} {
		t.Run(name, func(t *testing.T) {
			rec := serve(t, gw, http.MethodGet, Prefix+"/ops/backends", "", actor, true)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403: %s", rec.Code, rec.Body.String())
			}
			env := decodeEnvelope(t, rec)
			if env["code"] != "forbidden" {
				t.Fatalf("code = %v, want forbidden", env["code"])
			}
		})
	}
}

// --- GET /ops/anchors/{anchor} ----------------------------------------

func newOpsAnchorServer(t *testing.T, b *stubBackend, jobs *fakeExportJobs) *Server {
	t.Helper()
	return newExportTestServer(t, b, allowedRegistry(), jobs, newFakeUploader())
}

func TestOpsAnchorNeverExportedIsStale(t *testing.T) {
	gw := newOpsAnchorServer(t, &stubBackend{}, newFakeExportJobs())
	rec := serve(t, gw, http.MethodGet, Prefix+"/ops/anchors/human:alice", "", managerActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["anchor"] != "human:alice" || env["anchor_type"] != "human" || env["anchor_id"] != "alice" {
		t.Fatalf("anchor fields wrong: %v %v %v", env["anchor"], env["anchor_type"], env["anchor_id"])
	}
	if env["pc_scope_id"] != "scp_human_alice" {
		t.Fatalf("pc_scope_id = %v", env["pc_scope_id"])
	}
	if env["last_export"] != nil {
		t.Fatalf("last_export must be null when the anchor never exported, got %v", env["last_export"])
	}
	if env["stale"] != true {
		t.Fatalf("stale must be true without a done export, got %v", env["stale"])
	}
}

func TestOpsAnchorStaleFalseWhenEntriesOlderThanLastExport(t *testing.T) {
	b := &stubBackend{}
	b.exported = []memory.Entry{
		{ID: "art_1", Anchor: memory.Anchor{Kind: memory.KindHuman, ID: "alice"},
			UpdatedAt: testNow.Add(-time.Hour)},
	}
	jobs := newFakeExportJobs()
	jobs.seed(1, memory.Anchor{Kind: memory.KindHuman, ID: "alice"}, "json", meta.ExportJobStatusDone)
	gw := newOpsAnchorServer(t, b, jobs)
	rec := serve(t, gw, http.MethodGet, Prefix+"/ops/anchors/human:alice", "", managerActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	last, _ := env["last_export"].(map[string]any)
	if last == nil || last["job_id"].(float64) != 1 || last["status"] != "done" {
		t.Fatalf("last_export wrong: %v", env["last_export"])
	}
	if env["stale"] != false {
		t.Fatalf("stale must be false (entry older than the done export), got %v", env["stale"])
	}
}

func TestOpsAnchorStaleTrueWhenEntryNewerThanLastExport(t *testing.T) {
	b := &stubBackend{}
	b.exported = []memory.Entry{
		{ID: "art_1", Anchor: memory.Anchor{Kind: memory.KindHuman, ID: "alice"},
			UpdatedAt: testNow.Add(time.Hour)}, // newer than the job's updated_at
	}
	jobs := newFakeExportJobs()
	jobs.seed(1, memory.Anchor{Kind: memory.KindHuman, ID: "alice"}, "json", meta.ExportJobStatusDone)
	gw := newOpsAnchorServer(t, b, jobs)
	rec := serve(t, gw, http.MethodGet, Prefix+"/ops/anchors/human:alice", "", managerActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["stale"] != true {
		t.Fatalf("stale must be true (entry newer than the done export), got %v", env["stale"])
	}
}

func TestOpsAnchorStaleFallsBackToCreatedAt(t *testing.T) {
	b := &stubBackend{}
	b.exported = []memory.Entry{
		{ID: "art_1", Anchor: memory.Anchor{Kind: memory.KindHuman, ID: "alice"},
			// zero UpdatedAt, CreatedAt after the done export
			CreatedAt: testNow.Add(time.Hour)},
	}
	jobs := newFakeExportJobs()
	jobs.seed(1, memory.Anchor{Kind: memory.KindHuman, ID: "alice"}, "json", meta.ExportJobStatusDone)
	gw := newOpsAnchorServer(t, b, jobs)
	rec := serve(t, gw, http.MethodGet, Prefix+"/ops/anchors/human:alice", "", managerActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["stale"] != true {
		t.Fatalf("stale must be true via the created_at fallback, got %v", env["stale"])
	}
}

func TestOpsAnchorLatestDoneJobWins(t *testing.T) {
	jobs := newFakeExportJobs()
	older := memory.Anchor{Kind: memory.KindHuman, ID: "alice"}
	jobs.seed(1, older, "json", meta.ExportJobStatusDone)
	jobs.seed(2, older, "markdown", meta.ExportJobStatusDone)
	// A pending job must never be reported as the last export.
	jobs.seed(3, older, "json", meta.ExportJobStatusPending)
	gw := newOpsAnchorServer(t, &stubBackend{}, jobs)
	rec := serve(t, gw, http.MethodGet, Prefix+"/ops/anchors/human:alice", "", managerActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	last, _ := env["last_export"].(map[string]any)
	if last == nil || last["job_id"].(float64) != 2 || last["format"] != "markdown" {
		t.Fatalf("last_export must be the newest DONE job (id=2), got %v", env["last_export"])
	}
}

func TestOpsAnchorUnknownIs404(t *testing.T) {
	gw := newOpsAnchorServer(t, &stubBackend{}, newFakeExportJobs())
	rec := serve(t, gw, http.MethodGet, Prefix+"/ops/anchors/human:ghost", "", managerActor(), true)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["code"] != "not_found" {
		t.Fatalf("code = %v, want not_found", env["code"])
	}
}

func TestOpsAnchorInvalidSyntaxIs400(t *testing.T) {
	gw := newOpsAnchorServer(t, &stubBackend{}, newFakeExportJobs())
	rec := serve(t, gw, http.MethodGet, Prefix+"/ops/anchors/nocolon", "", managerActor(), true)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["code"] != "invalid_request" {
		t.Fatalf("code = %v, want invalid_request", env["code"])
	}
}

func TestOpsAnchorForbiddenNonL1EvenOwnAnchor(t *testing.T) {
	gw := newOpsAnchorServer(t, &stubBackend{}, newFakeExportJobs())
	// The worker's OWN agent anchor is still L1-only.
	rec := serve(t, gw, http.MethodGet, Prefix+"/ops/anchors/agent:worker-1", "", workerActor(), true)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["code"] != "forbidden" {
		t.Fatalf("code = %v, want forbidden", env["code"])
	}
}

func TestOpsAnchorBackendErrorIs503(t *testing.T) {
	b := &stubBackend{exportErr: ErrUpstreamUnavailable}
	jobs := newFakeExportJobs()
	jobs.seed(1, memory.Anchor{Kind: memory.KindHuman, ID: "alice"}, "json", meta.ExportJobStatusDone)
	gw := newOpsAnchorServer(t, b, jobs)
	rec := serve(t, gw, http.MethodGet, Prefix+"/ops/anchors/human:alice", "", managerActor(), true)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["code"] != "upstream_unavailable" {
		t.Fatalf("code = %v, want upstream_unavailable", env["code"])
	}
}

func TestOpsAnchorBackendVersionFromModule(t *testing.T) {
	b := &opsStubBackend{
		stubBackend: &stubBackend{},
		module:      ModuleInfo{Version: "9.9.9"},
		hasModule:   true,
	}
	gw := newExportTestServer(t, b, allowedRegistry(), newFakeExportJobs(), newFakeUploader())
	rec := serve(t, gw, http.MethodGet, Prefix+"/ops/anchors/human:alice", "", managerActor(), true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["backend_version"] != "9.9.9" {
		t.Fatalf("backend_version = %v, want 9.9.9", env["backend_version"])
	}
}

// --- PCProxyBackend provider seams -------------------------------------

func TestPCProxyBackendModuleInfo(t *testing.T) {
	dir := t.TempDir()
	manifest := `{"schema":1,"id":"powercontext","version":"1.5.2",
		"source":{"repo":"https://github.com/oceanbase/powercontext","commit":"ad0d0206",
			"ref":"powercontext-v1.5.2","registry":"pypi","kind":"wheel",
			"artifact_sha256":"091abe721cba7e7bc3a7304b934e166370aa9f8ed2428102d60791f877838875"},
		"protocol_version":"1","db_schema":"mem","kind":"module","transport":"uds",
		"socket":"/run/agentteams/modules/powercontext/powercontext.sock",
		"entrypoint":{"command":"python","args":["adapter.py"]},"capabilities":[],
		"endpoints":{"health":"/health/ready"}}`
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	b := NewPCProxyBackend(PCProxyConfig{ModuleDir: dir})
	mi, ok := b.ModuleInfo()
	if !ok {
		t.Fatal("ModuleInfo must parse the manifest")
	}
	if mi.ID != "powercontext" || mi.Version != "1.5.2" || mi.SourceCommit != "ad0d0206" ||
		mi.ArtifactSHA256 != "091abe721cba7e7bc3a7304b934e166370aa9f8ed2428102d60791f877838875" ||
		mi.ProtocolVersion != "1" || mi.Transport != "uds" || mi.DBSchema != "mem" {
		t.Fatalf("ModuleInfo fields wrong: %+v", mi)
	}

	// No module dir -> honest absence, not an error.
	b2 := NewPCProxyBackend(PCProxyConfig{})
	if _, ok := b2.ModuleInfo(); ok {
		t.Fatal("empty ModuleDir must report unknown")
	}

	// Malformed manifest -> honest absence.
	bad := t.TempDir()
	if err := os.WriteFile(filepath.Join(bad, "manifest.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	b3 := NewPCProxyBackend(PCProxyConfig{ModuleDir: bad})
	if _, ok := b3.ModuleInfo(); ok {
		t.Fatal("malformed manifest must report unknown")
	}
}

func TestPCProxyBackendCapabilities(t *testing.T) {
	pay := []byte(`{"search_modes":["auto","fts"],"artifact_families":["memory","atomic-memory"]}`)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/capabilities" || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer pc-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(pay)
	}))
	defer ts.Close()
	b := NewPCProxyBackend(PCProxyConfig{BaseURL: ts.URL, Token: "pc-tok"})
	raw, err := b.PCCapabilities(context.Background())
	if err != nil {
		t.Fatalf("PCCapabilities: %v", err)
	}
	if string(raw) != string(pay) {
		t.Fatalf("payload = %s, want raw pass-through %s", raw, pay)
	}

	// Non-2xx from PC -> ErrUpstreamUnavailable.
	ts500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts500.Close()
	b500 := NewPCProxyBackend(PCProxyConfig{BaseURL: ts500.URL, Token: "t"})
	if _, err := b500.PCCapabilities(context.Background()); !errors.Is(err, ErrUpstreamUnavailable) {
		t.Fatalf("err = %v, want ErrUpstreamUnavailable", err)
	}
}
