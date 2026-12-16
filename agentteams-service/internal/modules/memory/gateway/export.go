// export.go is the async export job face (design 1412-02 §4.1 L196 + §4.4
// L227/L231 + §3 DDL L158-159):
//
//	POST {Prefix}/anchors/{anchor}/export  -> 202 {job_id, status:"pending"}
//	GET  {Prefix}/exports/{job_id}         -> job row (status + object_key/sha256)
//
// A worker loop claims pending jobs (FIFO by id), exports the anchor's live
// entries through the content backend, serializes them (json | markdown),
// uploads the blob to the object store and then commits one meta
// transaction: job row running -> done, one memory_exports row, the blob's
// storage_refs row (owner_type=export, owner_id=job id) and the
// memory.export.done outbox event. Any failure moves the job to failed with
// its error text and enqueues memory.export.failed (design event list).
//
// v1 semantics (interpretation notes, mirroring the outbox publisher's v1
// notes from the same design):
//
//   - "async job -> presigned" (L196): the job face returns status +
//     object_key + sha256. v1 emits no presigned URL: the store client signs
//     requests with service-held credentials, and a query-string signed URL
//     would hand a time-boxed secret to every job reader. Blob download is
//     a consumer-side S3 read against object_key; presigned-URL generation is
//     deferred (documented, not silently dropped).
//   - "失败可重试" (L159): a failed job stays failed (terminal); retrying an
//     export means POSTing a new job. v1 has no auto-retry and no retry
//     endpoint — an export job snapshots "now", so an identical re-POST is
//     the honest retry.
//   - Idempotency-Key (L199 "所有写支持"): export job creation does not
//     consume the key — each POST appends a new pending job. The job row is
//     append-only state (a snapshot request), so replaying the POST cannot
//     change existing content; a replay produces a second snapshot, which is
//     the intended behavior for this face.
//   - The blob goes to the object store, never into the database (L159):
//     only object_key + sha256 + size land in the mem schema.
//   - Export jobs are W1-scoped: creating a job requires the caller's actor
//     policy to allow the anchor (same guard as entry writes); reading a job
//     returns 404 for any job whose anchor the caller may not name (W1
//     isolation — the row carries anchor_type/anchor_id, so an unscoped job
//     id would leak who exported what).
package gateway

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/meta"
)

// memory.export.* event types (design §4.4 event list).
const (
	EventExportDone   = "memory.export.done"
	EventExportFailed = "memory.export.failed"
)

// export formats (design L279 lists Markdown/JSON for the PC export
// surface; both are supported by this face, json is the default).
const (
	ExportFormatJSON     = "json"
	ExportFormatMarkdown = "markdown"
)

// ExportFormats are the accepted format values for POST export.
var ExportFormats = []string{ExportFormatJSON, ExportFormatMarkdown}

// --- store seam ------------------------------------------------------------

// ExportJobStore is the gateway's export-job write/read seam over the mem
// schema. NewExportJobStore adapts meta.Store: CompleteExportJobTx and
// FailExportJobTx run inside meta.Store.Tx, so the job row, the
// memory_exports row, the storage_refs row and the outbox event commit
// together (design L231).
type ExportJobStore interface {
	// CreateExportJob appends one pending job and returns its id.
	CreateExportJob(ctx context.Context, a memory.Anchor, format string, at time.Time) (int64, error)
	// GetExportJob returns the job row; sql.ErrNoRows when unknown.
	GetExportJob(ctx context.Context, id int64) (meta.ExportJob, error)
	// PendingExportJobs returns the jobs still waiting, oldest first.
	PendingExportJobs(ctx context.Context, limit int) ([]meta.ExportJob, error)
	// ClaimExportJob moves one pending job to running; claimed is false
	// when another worker won the claim first.
	ClaimExportJob(ctx context.Context, id int64, at time.Time) (bool, error)
	// LatestDoneExportJob returns the newest status=done job for the
	// anchor (highest id first); sql.ErrNoRows when the anchor has never
	// completed an export (the ops anchor-status face reads this).
	LatestDoneExportJob(ctx context.Context, a memory.Anchor) (meta.ExportJob, error)
	// CompleteExportJobTx commits the whole success fact in one meta
	// transaction. meta.ErrExportJobState means the job left the running
	// state first (nothing was committed).
	CompleteExportJobTx(ctx context.Context, jobID int64, objectKey, sha256 string, sizeBytes int64, a memory.Anchor, format string, at time.Time) error
	// FailExportJobTx commits the failure fact (job row + event) in one
	// meta transaction.
	FailExportJobTx(ctx context.Context, jobID int64, errMsg string, a memory.Anchor, at time.Time) error
}

type exportJobAdapter struct{ store meta.Store }

// NewExportJobStore returns the meta.Store-backed ExportJobStore.
func NewExportJobStore(store meta.Store) ExportJobStore { return &exportJobAdapter{store: store} }

func (ad *exportJobAdapter) CreateExportJob(ctx context.Context, a memory.Anchor, format string, at time.Time) (int64, error) {
	return ad.store.CreateExportJob(ctx, a, format, at)
}

func (ad *exportJobAdapter) GetExportJob(ctx context.Context, id int64) (meta.ExportJob, error) {
	return ad.store.GetExportJob(ctx, id)
}

func (ad *exportJobAdapter) PendingExportJobs(ctx context.Context, limit int) ([]meta.ExportJob, error) {
	return ad.store.PendingExportJobs(ctx, limit)
}

func (ad *exportJobAdapter) ClaimExportJob(ctx context.Context, id int64, at time.Time) (bool, error) {
	return ad.store.ClaimExportJob(ctx, id, at)
}

func (ad *exportJobAdapter) LatestDoneExportJob(ctx context.Context, a memory.Anchor) (meta.ExportJob, error) {
	return ad.store.LatestDoneExportJob(ctx, a)
}

func (ad *exportJobAdapter) CompleteExportJobTx(ctx context.Context, jobID int64, objectKey, sha256 string, sizeBytes int64, a memory.Anchor, format string, at time.Time) error {
	return ad.store.Tx(ctx, func(h meta.TxHandle) error {
		return h.CompleteExportJob(ctx, jobID, objectKey, sha256, sizeBytes, a, format, at)
	})
}

func (ad *exportJobAdapter) FailExportJobTx(ctx context.Context, jobID int64, errMsg string, a memory.Anchor, at time.Time) error {
	return ad.store.Tx(ctx, func(h meta.TxHandle) error {
		return h.FailExportJob(ctx, jobID, errMsg, a, at)
	})
}

// --- uploader seam ----------------------------------------------------------

// ObjectUploader writes one export blob to the object store under key. The
// v1 wiring is knowledge.S3Store.PutObject (the service's only object-store
// credential set, AGENTTEAMS_SERVICE_KNOWLEDGE_S3_*; blobs land in the
// shared bucket under the memory-exports/ prefix — single bucket,
// prefix-partitioned, per the design's ObjectStore S3 = blobs/exports/
// backups line).
type ObjectUploader interface {
	Upload(ctx context.Context, key string, content []byte) error
}

// --- worker -----------------------------------------------------------------

// ExportWorker is the v1 export-job worker (design L158: memory_export_jobs
// 承载异步导出状态; the blob goes to the object store). Same shape as the
// OutboxPublisher: one immediate pass, then a tick; one job at a time in id
// order; failures are logged and never stop the loop.
type ExportWorker struct {
	Jobs     ExportJobStore
	Backend  Backend
	Uploader ObjectUploader
	// Interval between passes; <= 0 means DefaultExportInterval.
	Interval time.Duration
	// Batch is the maximum pending jobs claimed per pass. <= 0 means
	// DefaultExportBatch.
	Batch int
	// Now supplies created/updated timestamps; nil means time.Now.
	Now func() time.Time
	// Log receives one line per failure; nil disables logging.
	Log func(event string, kv ...any)
}

const (
	// DefaultExportInterval is the v1 tick period (the design fixes no
	// value; 15s matches the outbox publisher cadence).
	DefaultExportInterval = 15 * time.Second
	// DefaultExportBatch caps one pass so a backlog cannot starve a pass.
	DefaultExportBatch = 10
)

// NewExportWorker returns an export worker over jobs with v1 defaults.
func NewExportWorker(jobs ExportJobStore, backend Backend, uploader ObjectUploader) *ExportWorker {
	return &ExportWorker{Jobs: jobs, Backend: backend, Uploader: uploader, Now: time.Now}
}

// Run blocks until ctx is canceled, processing pending jobs on each tick.
// It performs one immediate pass so a fresh service drains jobs created
// before the previous process died (their claim is re-taken because the
// crash left them pending or running-stale... note: a job stuck in
// "running" after a crash is NOT re-claimed in v1 — it stays running and
// is visible on the job face; an operator re-POSTs the export. This keeps
// the state machine one-directional and retry-by-new-job honest).
func (w *ExportWorker) Run(ctx context.Context) {
	w.processOnce(ctx)
	interval := w.Interval
	if interval <= 0 {
		interval = DefaultExportInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.processOnce(ctx)
		}
	}
}

// processOnce claims up to Batch pending jobs (id order) and processes
// each. Errors are logged and never propagate.
func (w *ExportWorker) processOnce(ctx context.Context) {
	batch := w.Batch
	if batch <= 0 {
		batch = DefaultExportBatch
	}
	jobs, err := w.Jobs.PendingExportJobs(ctx, batch)
	if err != nil {
		w.log("export pass failed", "error", err.Error())
		return
	}
	for _, j := range jobs {
		w.processJob(ctx, j)
	}
}

// processJob runs one claimed job to done or failed.
func (w *ExportWorker) processJob(ctx context.Context, j meta.ExportJob) {
	now := w.Now().UTC()
	claimed, err := w.Jobs.ClaimExportJob(ctx, j.ID, now)
	if err != nil {
		w.log("export claim failed", "job_id", j.ID, "error", err.Error())
		return
	}
	if !claimed {
		return // another worker won the claim; nothing to do
	}
	if err := w.runExport(ctx, j, now); err != nil {
		w.log("export job failed", "job_id", j.ID, "anchor", j.Anchor.String(), "error", err.Error())
	}
}

// runExport performs the export work and commits the success or failure
// fact.
func (w *ExportWorker) runExport(ctx context.Context, j meta.ExportJob, now time.Time) error {
	entries, err := w.Backend.Export(ctx, j.Anchor)
	if err != nil {
		return w.failJob(ctx, j, "backend export failed: "+err.Error(), now)
	}
	content, err := serializeExport(j.Format, j.Anchor, entries, now)
	if err != nil {
		return w.failJob(ctx, j, "serialize failed: "+err.Error(), now)
	}
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	key := exportObjectKey(j.Anchor, j.Format, j.ID, now)
	if err := w.Uploader.Upload(ctx, key, content); err != nil {
		return w.failJob(ctx, j, "object store upload failed: "+err.Error(), now)
	}
	err = w.Jobs.CompleteExportJobTx(ctx, j.ID, key, sha, int64(len(content)), j.Anchor, j.Format, now)
	if errors.Is(err, meta.ErrExportJobState) {
		// The job left the running state while we worked (manual cleanup).
		// The uploaded blob is unreferenced (no storage_refs row committed);
		// it is harmless garbage in the bucket and is left for bucket GC.
		w.log("export job lost the running state before completion", "job_id", j.ID)
		return nil
	}
	if err != nil {
		return fmt.Errorf("commit export success: %w", err)
	}
	w.log("export job done", "job_id", j.ID, "object_key", key, "sha256", sha, "size_bytes", len(content))
	return nil
}

// failJob records the failure fact (job row -> failed + event). A failure of
// the failure record is logged, never swallowed silently.
func (w *ExportWorker) failJob(ctx context.Context, j meta.ExportJob, errMsg string, now time.Time) error {
	if err := w.Jobs.FailExportJobTx(ctx, j.ID, truncateForDB(errMsg, 2048), j.Anchor, now); err != nil {
		w.log("export failure record failed", "job_id", j.ID, "error", err.Error())
		return fmt.Errorf("record export failure: %w", err)
	}
	return nil
}

func (w *ExportWorker) log(event string, kv ...any) {
	if w.Log != nil {
		w.Log(event, kv...)
	}
}

// truncateForDB bounds stored error text (the job row's error column and the
// event payload never carry unbounded upstream detail).
func truncateForDB(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// --- serialization ----------------------------------------------------------

// exportDocument is the machine-readable export artifact shape.
type exportDocument struct {
	Anchor     string         `json:"anchor"`
	Format     string         `json:"format"`
	ExportedAt time.Time      `json:"exported_at"`
	EntryCount int            `json:"entry_count"`
	Entries    []memory.Entry `json:"entries"`
}

// serializeExport renders one export artifact. json is the default
// machine format; markdown is the human-readable PC export surface (design
// L279 回滚 PC export Markdown/JSON).
func serializeExport(format string, a memory.Anchor, entries []memory.Entry, at time.Time) ([]byte, error) {
	switch format {
	case ExportFormatJSON, "":
		doc := exportDocument{
			Anchor:     a.String(),
			Format:     ExportFormatJSON,
			ExportedAt: at,
			EntryCount: len(entries),
			Entries:    entries,
		}
		if doc.Entries == nil {
			doc.Entries = []memory.Entry{}
		}
		return json.MarshalIndent(doc, "", "  ")
	case ExportFormatMarkdown:
		var b strings.Builder
		fmt.Fprintf(&b, "# Memory Export — %s\n\n", a.String())
		fmt.Fprintf(&b, "- Format: %s\n", ExportFormatMarkdown)
		fmt.Fprintf(&b, "- Exported at: %s\n", at.Format(time.RFC3339))
		fmt.Fprintf(&b, "- Entries: %d\n\n", len(entries))
		for i, e := range entries {
			fmt.Fprintf(&b, "## %d. %s\n\n", i+1, e.ID)
			fmt.Fprintf(&b, "- Content type: %s\n", e.ContentType)
			fmt.Fprintf(&b, "- Revision: %d\n", e.Revision)
			if e.Provenance.Actor != "" {
				fmt.Fprintf(&b, "- Provenance: actor=%s", e.Provenance.Actor)
				if e.Provenance.Tool != "" {
					fmt.Fprintf(&b, ", tool=%s", e.Provenance.Tool)
				}
				fmt.Fprintf(&b, "\n")
			}
			fmt.Fprintf(&b, "\n%s\n\n", e.Text)
		}
		return []byte(b.String()), nil
	default:
		return nil, fmt.Errorf("unsupported format %q", format)
	}
}

// exportObjectKey builds the deterministic blob key under the
// memory-exports/ prefix of the shared bucket:
//
//	memory-exports/<anchorType>/<anchorID>/<UTC-stamp>-job<id>.<ext>
//
// No credentials ever appear in the key (design §4.4 payload rule applies
// to object pointers too).
func exportObjectKey(a memory.Anchor, format string, jobID int64, at time.Time) string {
	ext := "json"
	if format == ExportFormatMarkdown {
		ext = "md"
	}
	return fmt.Sprintf("memory-exports/%s/%s/%s-job%d.%s",
		a.Kind, a.ID, at.UTC().Format("20060102T150405Z"), jobID, ext)
}

// --- wire shapes ------------------------------------------------------------

type exportRequest struct {
	Format string `json:"format"`
}

type exportCreatedResponse struct {
	JobID  int64  `json:"job_id"`
	Status string `json:"status"`
	Format string `json:"format"`
}

type exportJobView struct {
	JobID      int64     `json:"job_id"`
	AnchorType string    `json:"anchor_type"`
	AnchorID   string    `json:"anchor_id"`
	Format     string    `json:"format"`
	Status     string    `json:"status"`
	ObjectKey  string    `json:"object_key,omitempty"`
	SHA256     string    `json:"sha256,omitempty"`
	Error      string    `json:"error,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// --- handlers ---------------------------------------------------------------

// readExportRequest decodes the optional JSON body {"format": ...}; an
// empty body means the default format.
func readExportRequest(r *http.Request) (exportRequest, error) {
	var req exportRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		return exportRequest{}, err
	}
	return req, nil
}

// handleCreateExport serves POST {Prefix}/anchors/{anchor}/export
// (design L196): async job -> 202 + job_id.
func (s *Server) handleCreateExport(w http.ResponseWriter, r *http.Request) {
	anchor, ok := parseAnchorAndAuthorize(w, r)
	if !ok {
		return
	}
	// The export face needs the worker seams wired; without them the job
	// would sit pending forever, so fail fast with an honest 503.
	if s.cfg.ExportJobs == nil || s.cfg.Uploader == nil {
		writeError(w, http.StatusServiceUnavailable, httputil.CodeUpstreamUnavailable,
			"memory export service is not wired")
		return
	}
	// The anchor must be registered: an export of an unknown anchor is a
	// 404, not a job that the worker would later fail.
	if !s.resolveAnchor(w, r, anchor) {
		return
	}
	req, err := readExportRequest(r)
	if err != nil {
		writeBadRequest(w, "malformed JSON body")
		return
	}
	format := strings.ToLower(strings.TrimSpace(req.Format))
	if format == "" {
		format = ExportFormatJSON
	}
	valid := false
	for _, f := range ExportFormats {
		if format == f {
			valid = true
			break
		}
	}
	if !valid {
		writeError(w, http.StatusBadRequest, httputil.CodeInvalidRequest,
			"format must be one of: json, markdown")
		return
	}
	jobID, err := s.cfg.ExportJobs.CreateExportJob(r.Context(), anchor, format, s.cfg.Now().UTC())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusAccepted, exportCreatedResponse{
		JobID: jobID, Status: meta.ExportJobStatusPending, Format: format,
	})
}

// handleGetExportJob serves GET {Prefix}/exports/{job_id} (design L227):
// pending|running|done|failed + object_key/sha256. W1 isolation: a job whose
// anchor the caller may not name answers 404 (indistinguishable from an
// unknown id — the row carries anchor_type/anchor_id).
func (s *Server) handleGetExportJob(w http.ResponseWriter, r *http.Request) {
	jobID, err := strconv.ParseInt(r.PathValue("job_id"), 10, 64)
	if err != nil || jobID < 1 {
		writeBadRequest(w, "job_id must be a positive integer")
		return
	}
	if s.cfg.ExportJobs == nil {
		writeError(w, http.StatusServiceUnavailable, httputil.CodeUpstreamUnavailable,
			"memory export service is not wired")
		return
	}
	job, err := s.cfg.ExportJobs.GetExportJob(r.Context(), jobID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, httputil.CodeNotFound, "export job not found")
		return
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	actor := ActorFromContext(r.Context())
	if !actor.Allowed(job.Anchor.Kind, job.Anchor.ID) {
		// W1 isolation: never reveal that the job exists at all.
		writeError(w, http.StatusNotFound, httputil.CodeNotFound, "export job not found")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, exportJobView{
		JobID:      job.ID,
		AnchorType: string(job.Anchor.Kind),
		AnchorID:   job.Anchor.ID,
		Format:     job.Format,
		Status:     job.Status,
		ObjectKey:  job.ObjectKey,
		SHA256:     job.SHA256,
		Error:      job.Error,
		CreatedAt:  job.CreatedAt,
		UpdatedAt:  job.UpdatedAt,
	})
}
