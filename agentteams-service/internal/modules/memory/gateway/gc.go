package gateway

import (
	"context"
	"fmt"
	"time"
)

// gc.go implements the v1 object-store GC worker (design 1412-02 L158:
// storage_refs is the single reference source for object-store GC — a
// blob is deleted only at refcount 0; §5.5 L270: no blob deletion until
// refcount 0; §7 L317: the "GC backlog" metric — an object that failed to
// delete simply stays and is retried on the next pass).
//
// v1 scope and invariants:
//
//  1. Prefix ownership. The worker sweeps only the memory-exports/ prefix
//     (ExportPrefix) of the shared bucket: the memory export worker is the
//     only writer under that prefix, so an object there with zero
//     storage_refs rows is garbage by construction (or the blob of a
//     lost-race export that export.go's runExport explicitly leaves for
//     bucket GC). Objects under any other prefix (agent workspaces, ...)
//     are never touched.
//
//  2. The refcount decides. An object is deleted only when
//     RefCounter.RefCountForObjectKey(key) == 0, i.e. storage_refs — the
//     design's single reference source — holds no row for it. Referenced
//     objects are never deleted, no matter how old.
//
//  3. Young-object grace. Objects whose LastModified is younger than
//     gcMinObjectAge (or whose LastModified the store did not report) are
//     never deleted in a pass. This protects the export worker's upload ->
//     commit window: the blob is Put before the meta transaction commits
//     its storage_refs row, so a seconds-old blob with no ref row is
//     almost certainly still in flight, not garbage.
//
//  4. Fail-closed. A pass is two-phase: first list all candidates and
//     count every ref, then delete. Any list or count error aborts the
//     whole pass with zero deletions. A single delete failure does not
//     stop the pass (that object stays put — backlog — and is retried on
//     the next tick).
//
// No API route exposes GC in v1: it is a background worker started with
// the service (design §7 lists GC backlog among the service metrics; the
// worker's log lines are the v1 observability surface).

// ExportPrefix is the sole object-key prefix under which the memory plane
// writes blobs (exportObjectKey). The GC worker owns exactly this prefix.
const ExportPrefix = "memory-exports/"

const (
	// DefaultGCInterval is the v1 sweep period. The design fixes no value;
	// GC is a cleanup path, not a latency-critical one, so it runs slower
	// than the export worker (15s).
	DefaultGCInterval = 60 * time.Second
	// gcMinObjectAge is the young-object grace window: an object modified
	// less than this long ago is never deleted, even at refcount 0. Ten
	// minutes dwarfs the export worker's upload -> commit window (seconds)
	// while keeping real garbage (lost-race blobs, manually orphaned
	// objects) reachable in minutes, not days.
	gcMinObjectAge = 10 * time.Minute
)

// GCObject is one candidate object from a store listing.
type GCObject struct {
	Key string
	// LastModified is the store-reported modification time (zero when the
	// store did not report one; a zero time makes the object "young", so
	// it is never deleted).
	LastModified time.Time
}

// GCObjectStore is the object-store face the GC worker needs: enumerate the
// candidate keys under the export prefix, and delete one orphaned key.
type GCObjectStore interface {
	ListObjects(ctx context.Context, prefix string) ([]GCObject, error)
	DeleteObject(ctx context.Context, key string) error
}

// RefCounter is the GC's reference source (design 1412-02 L158:
// storage_refs is the single reference source for object-store GC).
// *meta.MySQL satisfies it via RefCountForObjectKey.
type RefCounter interface {
	RefCountForObjectKey(ctx context.Context, objectKey string) (int, error)
}

// GCSweepResult is the outcome of one sweep pass.
type GCSweepResult struct {
	Scanned int      // objects listed under the prefix
	Kept    int      // referenced, or too young to judge
	Deleted []string // keys whose DeleteObject succeeded
	Failed  int      // delete attempts that errored (remain backlog)
}

// GCWorker sweeps the export prefix periodically (same shape as
// ExportWorker: one immediate pass, then a tick; failures are logged and
// never stop the loop).
type GCWorker struct {
	// Refs supplies object refcounts (the single reference source).
	Refs RefCounter
	// Objects lists candidate keys and performs deletions.
	Objects GCObjectStore
	// Prefix is the object-key prefix this worker owns.
	Prefix string
	// Interval between passes; <= 0 means DefaultGCInterval.
	Interval time.Duration
	// Now supplies the sweep clock; nil means time.Now.
	Now func() time.Time
	// Log receives one line per notable event (deletion, failure, error);
	// nil disables logging.
	Log func(event string, kv ...any)
}

// NewGCWorker returns a GC worker over the memory-exports/ prefix with v1
// defaults.
func NewGCWorker(refs RefCounter, objects GCObjectStore) *GCWorker {
	return &GCWorker{Refs: refs, Objects: objects, Prefix: ExportPrefix, Now: time.Now}
}

// Run blocks until ctx is canceled, sweeping on each tick. It performs one
// immediate pass so garbage accumulated while the previous process was
// down is reclaimed right after startup.
func (w *GCWorker) Run(ctx context.Context) {
	w.sweepOnce(ctx)
	interval := w.Interval
	if interval <= 0 {
		interval = DefaultGCInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.sweepOnce(ctx)
		}
	}
}

// sweepOnce runs one pass, logging (not returning) its outcome.
func (w *GCWorker) sweepOnce(ctx context.Context) {
	res, err := w.Sweep(ctx)
	if err != nil {
		w.log("gc sweep failed", "error", err.Error())
		return
	}
	if len(res.Deleted) > 0 || res.Failed > 0 {
		w.log("gc sweep", "scanned", res.Scanned, "kept", res.Kept, "deleted", len(res.Deleted), "failed", res.Failed)
	}
}

// Sweep executes one pass. It returns a non-nil error only when the pass
// could not complete safely (a list or count failure), in which case
// nothing was deleted.
func (w *GCWorker) Sweep(ctx context.Context) (GCSweepResult, error) {
	objects, err := w.Objects.ListObjects(ctx, w.Prefix)
	if err != nil {
		return GCSweepResult{}, fmt.Errorf("memory/gateway gc: list %q: %w", w.Prefix, err)
	}
	now := w.Now()

	// Phase 1 (count): decide every candidate before deleting anything.
	// A refcount query failure aborts the whole pass — fail-closed.
	var orphans []string
	res := GCSweepResult{Scanned: len(objects)}
	for _, o := range objects {
		n, err := w.Refs.RefCountForObjectKey(ctx, o.Key)
		if err != nil {
			return GCSweepResult{}, fmt.Errorf("memory/gateway gc: count refs for %q: %w", o.Key, err)
		}
		if n > 0 || w.young(o.LastModified, now) {
			res.Kept++
			continue
		}
		orphans = append(orphans, o.Key)
	}

	// Phase 2 (delete): remove the counted orphans. One delete failure is
	// backlog, not a pass failure.
	for _, key := range orphans {
		if err := w.Objects.DeleteObject(ctx, key); err != nil {
			res.Failed++
			w.log("gc delete failed", "object_key", key, "error", err.Error())
			continue
		}
		res.Deleted = append(res.Deleted, key)
		w.log("gc object deleted", "object_key", key, "refcount", 0)
	}
	return res, nil
}

// young reports whether the object is inside the grace window (or its age
// is unverifiable).
func (w *GCWorker) young(lastModified, now time.Time) bool {
	if lastModified.IsZero() {
		return true
	}
	return now.Sub(lastModified) < gcMinObjectAge
}

func (w *GCWorker) log(event string, kv ...any) {
	if w.Log != nil {
		w.Log(event, kv...)
	}
}
