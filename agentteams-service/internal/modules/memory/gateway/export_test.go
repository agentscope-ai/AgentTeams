package gateway

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/meta"
)

// --- fakes -------------------------------------------------------------

type fakeExportJobs struct {
	mu           sync.Mutex
	jobs         map[int64]meta.ExportJob
	next         int64
	createErr    error
	pending      []meta.ExportJob
	claimLose    bool
	completeErr  error
	failErr      error
	completeArgs []completeRecord
	failArgs     []failRecord
	claimed      []int64
}

type completeRecord struct {
	JobID     int64
	ObjectKey string
	SHA256    string
	Size      int64
	Anchor    memory.Anchor
	Format    string
}

type failRecord struct {
	JobID  int64
	Msg    string
	Anchor memory.Anchor
}

func newFakeExportJobs() *fakeExportJobs {
	return &fakeExportJobs{jobs: map[int64]meta.ExportJob{}}
}

func (f *fakeExportJobs) CreateExportJob(_ context.Context, a memory.Anchor, format string, _ time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return 0, f.createErr
	}
	f.next++
	f.jobs[f.next] = meta.ExportJob{ID: f.next, Anchor: a, Format: format, Status: meta.ExportJobStatusPending}
	return f.next, nil
}

func (f *fakeExportJobs) seed(id int64, a memory.Anchor, format, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs[id] = meta.ExportJob{ID: id, Anchor: a, Format: format, Status: status,
		ObjectKey: "memory-exports/human/alice/k.json", SHA256: "abc",
		CreatedAt: testNow, UpdatedAt: testNow}
}

func (f *fakeExportJobs) GetExportJob(_ context.Context, id int64) (meta.ExportJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j, ok := f.jobs[id]
	if !ok {
		return meta.ExportJob{}, sql.ErrNoRows
	}
	return j, nil
}

func (f *fakeExportJobs) PendingExportJobs(_ context.Context, limit int) ([]meta.ExportJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.pending) > limit {
		return f.pending[:limit], nil
	}
	return f.pending, nil
}

func (f *fakeExportJobs) ClaimExportJob(_ context.Context, id int64, _ time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.claimLose {
		return false, nil
	}
	f.claimed = append(f.claimed, id)
	if j, ok := f.jobs[id]; ok {
		j.Status = meta.ExportJobStatusRunning
		f.jobs[id] = j
	}
	return true, nil
}

func (f *fakeExportJobs) CompleteExportJobTx(_ context.Context, jobID int64, objectKey, sha string, size int64, a memory.Anchor, format string, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.completeErr != nil {
		return f.completeErr
	}
	f.completeArgs = append(f.completeArgs, completeRecord{JobID: jobID, ObjectKey: objectKey, SHA256: sha, Size: size, Anchor: a, Format: format})
	if j, ok := f.jobs[jobID]; ok {
		j.Status = meta.ExportJobStatusDone
		j.ObjectKey = objectKey
		j.SHA256 = sha
		f.jobs[jobID] = j
	}
	return nil
}

// LatestDoneExportJob returns the highest-id status=done job for the
// anchor, mirroring the meta.Store SQL (id DESC LIMIT 1).
func (f *fakeExportJobs) LatestDoneExportJob(_ context.Context, a memory.Anchor) (meta.ExportJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var (
		best   meta.ExportJob
		found  bool
		latest int64 = -1
	)
	for _, j := range f.jobs {
		if j.Status != meta.ExportJobStatusDone || j.Anchor != a {
			continue
		}
		if !found || j.ID > latest {
			found, best, latest = true, j, j.ID
		}
	}
	if !found {
		return meta.ExportJob{}, sql.ErrNoRows
	}
	return best, nil
}

func (f *fakeExportJobs) FailExportJobTx(_ context.Context, jobID int64, msg string, a memory.Anchor, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failErr != nil {
		return f.failErr
	}
	f.failArgs = append(f.failArgs, failRecord{JobID: jobID, Msg: msg, Anchor: a})
	if j, ok := f.jobs[jobID]; ok {
		j.Status = meta.ExportJobStatusFailed
		j.Error = msg
		f.jobs[jobID] = j
	}
	return nil
}

type fakeUploader struct {
	mu    sync.Mutex
	keys  map[string][]byte
	err   error
	calls int
}

func newFakeUploader() *fakeUploader { return &fakeUploader{keys: map[string][]byte{}} }

func (u *fakeUploader) Upload(_ context.Context, key string, content []byte) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls++
	if u.err != nil {
		return u.err
	}
	u.keys[key] = append([]byte(nil), content...)
	return nil
}

func (u *fakeUploader) stored(key string) ([]byte, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.keys[key]
	return b, ok
}

// --- HTTP wiring ---------------------------------------------------------

func newExportTestServer(t *testing.T, b Backend, r AnchorStore, jobs ExportJobStore, up ObjectUploader) *Server {
	t.Helper()
	gw, err := New(Config{
		Backend: b, Registry: r, Meta: &fakeOutbox{},
		BearerToken: testBearer, ClaimsSecret: testSecret,
		Now:        func() time.Time { return testNow },
		ExportJobs: jobs, Uploader: up,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return gw
}

func serveSigned(t *testing.T, gw *Server, method, path, body string, actor Actor) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	gw.Mount(testMounter{mux})
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testBearer)
	setActorHeaders(req, actor)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// --- POST /anchors/{anchor}/export ----------------------------------------

func TestCreateExportDefaultsToJSON(t *testing.T) {
	jobs := newFakeExportJobs()
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), jobs, newFakeUploader())
	rec := serveSigned(t, gw, http.MethodPost, Prefix+"/anchors/human:alice/export", "", managerActor())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (%s)", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["job_id"].(float64) != 1 || env["status"] != meta.ExportJobStatusPending || env["format"] != ExportFormatJSON {
		t.Fatalf("body = %v", env)
	}
}

func TestCreateExportExplicitMarkdown(t *testing.T) {
	jobs := newFakeExportJobs()
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), jobs, newFakeUploader())
	rec := serveSigned(t, gw, http.MethodPost, Prefix+"/anchors/team:t-1/export", `{"format":"markdown"}`, systemActor())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["format"] != ExportFormatMarkdown {
		t.Fatalf("format = %v", env["format"])
	}
}

func TestCreateExportRejectsUnknownFormat(t *testing.T) {
	jobs := newFakeExportJobs()
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), jobs, newFakeUploader())
	rec := serveSigned(t, gw, http.MethodPost, Prefix+"/anchors/human:alice/export", `{"format":"pdf"}`, managerActor())
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
}

func TestCreateExportL2ForbiddenOnForeignAnchor(t *testing.T) {
	jobs := newFakeExportJobs()
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), jobs, newFakeUploader())
	// worker worker-1 may only name agent:worker-1 — human:alice is foreign.
	rec := serveSigned(t, gw, http.MethodPost, Prefix+"/anchors/human:alice/export", "", workerActor())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (%s)", rec.Code, rec.Body.String())
	}
}

func TestCreateExportUnregisteredAnchor(t *testing.T) {
	jobs := newFakeExportJobs()
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), jobs, newFakeUploader())
	rec := serveSigned(t, gw, http.MethodPost, Prefix+"/anchors/human:ghost/export", "", systemActor())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
}

func TestCreateExportUnwiredFace503(t *testing.T) {
	// No ExportJobs/Uploader wired: fail fast with an honest 503.
	gw := newTestServer(t, &stubBackend{}, allowedRegistry())
	mux := http.NewServeMux()
	gw.Mount(testMounter{mux})
	req := httptest.NewRequest(http.MethodPost, Prefix+"/anchors/human:alice/export", strings.NewReader(""))
	req.Header.Set("Authorization", "Bearer "+testBearer)
	setActorHeaders(req, managerActor())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", rec.Code, rec.Body.String())
	}
}

// --- GET /exports/{job_id} --------------------------------------------------

func TestGetExportJobDoneRow(t *testing.T) {
	jobs := newFakeExportJobs()
	jobs.seed(7, memory.Anchor{Kind: memory.KindHuman, ID: "alice"}, ExportFormatJSON, meta.ExportJobStatusDone)
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), jobs, newFakeUploader())
	rec := serveSigned(t, gw, http.MethodGet, Prefix+"/exports/7", "", managerActor())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["job_id"].(float64) != 7 || env["status"] != "done" || env["object_key"] != "memory-exports/human/alice/k.json" || env["sha256"] != "abc" {
		t.Fatalf("body = %v", env)
	}
}

func TestGetExportJobUnknown404(t *testing.T) {
	jobs := newFakeExportJobs()
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), jobs, newFakeUploader())
	rec := serveSigned(t, gw, http.MethodGet, Prefix+"/exports/999", "", systemActor())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
}

func TestGetExportJobNonInteger400(t *testing.T) {
	jobs := newFakeExportJobs()
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), jobs, newFakeUploader())
	rec := serveSigned(t, gw, http.MethodGet, Prefix+"/exports/abc", "", systemActor())
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
}

func TestGetExportJobL2CrossAnchorIs404(t *testing.T) {
	jobs := newFakeExportJobs()
	// Job on team:t-1 exists, but L2 human:alice may only name human:alice
	// and team:t-1... t-9 is foreign → the row must stay invisible (404,
	// not 403 — W1 isolation, no existence leak).
	jobs.seed(5, memory.Anchor{Kind: memory.KindTeam, ID: "t-9"}, ExportFormatJSON, meta.ExportJobStatusDone)
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), jobs, newFakeUploader())
	rec := serveSigned(t, gw, http.MethodGet, Prefix+"/exports/5", "", humanActor())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
}

func TestGetExportJobL2OwnAnchorIs200(t *testing.T) {
	jobs := newFakeExportJobs()
	jobs.seed(6, memory.Anchor{Kind: memory.KindHuman, ID: "alice"}, ExportFormatJSON, meta.ExportJobStatusPending)
	gw := newExportTestServer(t, &stubBackend{}, allowedRegistry(), jobs, newFakeUploader())
	rec := serveSigned(t, gw, http.MethodGet, Prefix+"/exports/6", "", humanActor())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	if env["status"] != meta.ExportJobStatusPending {
		t.Fatalf("status = %v", env["status"])
	}
}

func TestGetExportJobUnwiredFace503(t *testing.T) {
	gw := newTestServer(t, &stubBackend{}, allowedRegistry())
	mux := http.NewServeMux()
	gw.Mount(testMounter{mux})
	req := httptest.NewRequest(http.MethodGet, Prefix+"/exports/1", nil)
	req.Header.Set("Authorization", "Bearer "+testBearer)
	setActorHeaders(req, managerActor())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", rec.Code, rec.Body.String())
	}
}

// --- worker ------------------------------------------------------------------

func oneEntry(a memory.Anchor) []memory.Entry {
	return []memory.Entry{{
		ID: "e1", Anchor: a, ContentType: "markdown", Text: "remembered fact",
		Revision: 1, ETag: "etag-1",
		Provenance: memory.Provenance{Actor: "alice", Tool: "remember"},
		CreatedAt:  testNow, UpdatedAt: testNow,
	}}
}

func TestExportWorkerHappyPath(t *testing.T) {
	a := memory.Anchor{Kind: memory.KindHuman, ID: "alice"}
	jobs := newFakeExportJobs()
	jobs.seed(1, a, ExportFormatJSON, meta.ExportJobStatusPending)
	jobs.pending = []meta.ExportJob{{ID: 1, Anchor: a, Format: ExportFormatJSON, Status: meta.ExportJobStatusPending}}
	backend := &stubBackend{}
	backend.exported = oneEntry(a)
	up := newFakeUploader()

	w := NewExportWorker(jobs, backend, up)
	w.Now = func() time.Time { return testNow }
	w.processOnce(context.Background())

	if len(jobs.claimed) != 1 || jobs.claimed[0] != 1 {
		t.Fatalf("claimed = %v", jobs.claimed)
	}
	if len(jobs.completeArgs) != 1 {
		t.Fatalf("complete calls = %d, want 1 (%v)", len(jobs.completeArgs), jobs.failArgs)
	}
	rec := jobs.completeArgs[0]
	wantKey := "memory-exports/human/alice/20231114T221320Z-job1.json"
	if rec.ObjectKey != wantKey {
		t.Fatalf("object key = %q, want %q", rec.ObjectKey, wantKey)
	}
	if rec.Format != ExportFormatJSON || rec.Size == 0 {
		t.Fatalf("record = %+v", rec)
	}
	content, ok := up.stored(wantKey)
	if !ok {
		t.Fatalf("uploader keys = %v", up.keys)
	}
	sum := sha256.Sum256(content)
	if hex.EncodeToString(sum[:]) != rec.SHA256 {
		t.Fatalf("sha256 mismatch: record %s vs blob %s", rec.SHA256, hex.EncodeToString(sum[:]))
	}
	var doc map[string]any
	if err := json.Unmarshal(content, &doc); err != nil {
		t.Fatalf("artifact is not JSON: %v", err)
	}
	if doc["anchor"] != "human:alice" || doc["entry_count"].(float64) != 1 {
		t.Fatalf("artifact = %v", doc)
	}
	// The job row now reports done with the same key.
	j, _ := jobs.GetExportJob(context.Background(), 1)
	if j.Status != meta.ExportJobStatusDone || j.ObjectKey != wantKey {
		t.Fatalf("job row = %+v", j)
	}
}

func TestExportWorkerUploadFailureMarksFailed(t *testing.T) {
	a := memory.Anchor{Kind: memory.KindHuman, ID: "alice"}
	jobs := newFakeExportJobs()
	jobs.seed(2, a, ExportFormatJSON, meta.ExportJobStatusPending)
	jobs.pending = []meta.ExportJob{{ID: 2, Anchor: a, Format: ExportFormatJSON, Status: meta.ExportJobStatusPending}}
	up := newFakeUploader()
	up.err = errors.New("endpoint refused")
	w := NewExportWorker(jobs, &stubBackend{exported: oneEntry(a)}, up)
	w.Now = func() time.Time { return testNow }
	w.processOnce(context.Background())

	if len(jobs.completeArgs) != 0 {
		t.Fatalf("unexpected complete: %v", jobs.completeArgs)
	}
	if len(jobs.failArgs) != 1 || !strings.Contains(jobs.failArgs[0].Msg, "object store upload failed") {
		t.Fatalf("fail args = %+v", jobs.failArgs)
	}
	if !strings.Contains(jobs.failArgs[0].Msg, "endpoint refused") {
		t.Fatalf("error summary = %q", jobs.failArgs[0].Msg)
	}
}

func TestExportWorkerBackendFailureMarksFailed(t *testing.T) {
	a := memory.Anchor{Kind: memory.KindHuman, ID: "alice"}
	jobs := newFakeExportJobs()
	jobs.seed(3, a, ExportFormatJSON, meta.ExportJobStatusPending)
	jobs.pending = []meta.ExportJob{{ID: 3, Anchor: a, Format: ExportFormatJSON, Status: meta.ExportJobStatusPending}}
	backend := &stubBackend{}
	backend.exportErr = errors.New("seekdb down")
	w := NewExportWorker(jobs, backend, newFakeUploader())
	w.Now = func() time.Time { return testNow }
	w.processOnce(context.Background())

	if len(jobs.failArgs) != 1 || !strings.Contains(jobs.failArgs[0].Msg, "backend export failed") {
		t.Fatalf("fail args = %+v", jobs.failArgs)
	}
}

func TestExportWorkerClaimLoseSkips(t *testing.T) {
	a := memory.Anchor{Kind: memory.KindHuman, ID: "alice"}
	jobs := newFakeExportJobs()
	jobs.seed(4, a, ExportFormatJSON, meta.ExportJobStatusPending)
	jobs.pending = []meta.ExportJob{{ID: 4, Anchor: a, Format: ExportFormatJSON, Status: meta.ExportJobStatusPending}}
	jobs.claimLose = true
	up := newFakeUploader()
	w := NewExportWorker(jobs, &stubBackend{}, up)
	w.Now = func() time.Time { return testNow }
	w.processOnce(context.Background())

	if up.calls != 0 || len(jobs.completeArgs) != 0 || len(jobs.failArgs) != 0 {
		t.Fatalf("lost claim must be a no-op: uploads=%d complete=%v fail=%v", up.calls, jobs.completeArgs, jobs.failArgs)
	}
}

func TestExportWorkerMarkdownArtifact(t *testing.T) {
	a := memory.Anchor{Kind: memory.KindHuman, ID: "alice"}
	jobs := newFakeExportJobs()
	jobs.seed(5, a, ExportFormatMarkdown, meta.ExportJobStatusPending)
	jobs.pending = []meta.ExportJob{{ID: 5, Anchor: a, Format: ExportFormatMarkdown, Status: meta.ExportJobStatusPending}}
	up := newFakeUploader()
	w := NewExportWorker(jobs, &stubBackend{exported: oneEntry(a)}, up)
	w.Now = func() time.Time { return testNow }
	w.processOnce(context.Background())

	wantKey := "memory-exports/human/alice/20231114T221320Z-job5.md"
	content, ok := up.stored(wantKey)
	if !ok {
		t.Fatalf("uploader keys = %v", up.keys)
	}
	if !strings.HasPrefix(string(content), "# Memory Export — human:alice\n") {
		t.Fatalf("artifact = %q", string(content))
	}
	if !strings.Contains(string(content), "remembered fact") {
		t.Fatalf("artifact missing entry text: %q", string(content))
	}
}

func TestExportWorkerEmptyEntriesStillCompletes(t *testing.T) {
	a := memory.Anchor{Kind: memory.KindTeam, ID: "t-1"}
	jobs := newFakeExportJobs()
	jobs.seed(6, a, ExportFormatJSON, meta.ExportJobStatusPending)
	jobs.pending = []meta.ExportJob{{ID: 6, Anchor: a, Format: ExportFormatJSON, Status: meta.ExportJobStatusPending}}
	up := newFakeUploader()
	w := NewExportWorker(jobs, &stubBackend{}, up) // zero exported entries
	w.Now = func() time.Time { return testNow }
	w.processOnce(context.Background())

	if len(jobs.completeArgs) != 1 {
		t.Fatalf("complete = %v fail = %v", jobs.completeArgs, jobs.failArgs)
	}
	content, _ := up.stored(jobs.completeArgs[0].ObjectKey)
	var doc struct {
		EntryCount int   `json:"entry_count"`
		Entries    []any `json:"entries"`
	}
	if err := json.Unmarshal(content, &doc); err != nil {
		t.Fatalf("artifact: %v", err)
	}
	if doc.EntryCount != 0 || doc.Entries == nil {
		t.Fatalf("artifact = %d entries %v", doc.EntryCount, doc.Entries)
	}
}

func TestSerializeExportRejectsUnknownFormat(t *testing.T) {
	if _, err := serializeExport("pdf", memory.Anchor{Kind: memory.KindHuman, ID: "h"}, nil, testNow); err == nil {
		t.Fatal("unknown format must error")
	}
}

func TestExportObjectKeyShape(t *testing.T) {
	k := exportObjectKey(memory.Anchor{Kind: memory.KindAgent, ID: "w-1"}, ExportFormatJSON, 42, testNow)
	if k != "memory-exports/agent/w-1/20231114T221320Z-job42.json" {
		t.Fatalf("key = %q", k)
	}
	kmd := exportObjectKey(memory.Anchor{Kind: memory.KindAgent, ID: "w-1"}, ExportFormatMarkdown, 42, testNow)
	if kmd != "memory-exports/agent/w-1/20231114T221320Z-job42.md" {
		t.Fatalf("key = %q", kmd)
	}
}
