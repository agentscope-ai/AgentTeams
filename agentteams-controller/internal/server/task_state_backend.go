// TaskStateBackend — task/v1 protocol storage abstraction (task/v1 design).
//
// The task/v1 protocol operation surface (agt task CLI → /api/v1/tasks/*)
// reduces to seven storage primitives:
//
//   - ReadTask           ← task meta.json read (every GET surface)
//   - CommitTaskMeta     ← CAS meta write (submit/complete/cancel/review/
//     begin/plan + PUT /tasks/{id}/meta); returns
//     the new version token after the write
//   - CreateTaskMeta     ← strict create-if-absent meta creation (the
//     deterministic-key first write; an existing
//     object is a conflict, unlike blobs); returns
//     the new version token after the write
//   - ExistsTask         ← task record presence probe (create-path
//     pre-check + key-resolution probes)
//   - StoreCandidateBlob ← immutable report/spec blob, create-if-absent
//     (idempotent identity across retries — the
//     "persist the artifact before committing state"
//     protocol ordering)
//   - ReadBlob           ← blob read-back (post-store verification +
//     resource reads)
//   - ListTaskDocs       ← task documents of one team scope (the recovery
//
// discovery face, the recovery cutover)
//
// The design doc's QueueNotificationIntent/ReadDeliveries pair maps onto
// ReadTask/CommitTaskMeta: task notifications and delivery receipts are
// fields inside the task meta.json, not separate storage objects (and
// keeps delivery receipts controller-side, outside the cutover surface).
//
// CAS alignment (task/v1 design): the file backend's version token is the
// MD5 ETag of the meta.json content (MinIO single-part PutObject semantics);
// the R1 backend will map the same token to tasks.version. Both sides
// resolve a conflict as 409 + reload, never blind retry.
package server

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// ErrTaskVersionConflict is the storage-level CAS failure for task state:
// the object's current version did not equal expectedVersion, so nothing
// was written. Callers must surface HTTP 409 and re-read, never retry
// blindly (protocol ordering preserved — the artifact blob is already
// durable; only the meta commit is re-run).
var ErrTaskVersionConflict = errors.New("taskstate: version conflict (cas failed)")

// TaskStateBackend is the task/v1 protocol's storage abstraction. The
// selection between implementations is one env flag
// (AGENTTEAMS_TASKFORGE_TASK_V1_BACKEND=file|r1, default file); the W-series
// flag sequence (dual-write → read cutover → stop file writes → route
// closure) rides on top in .
type TaskStateBackend interface {
	// ReadTask loads the task meta.json at key. version is the opaque CAS
	// token to pass back to CommitTaskMeta (file backend: MD5 ETag of the
	// content — the same token a client can send as If-Match; R1 backend:
	// tasks.version rendered as a string).
	ReadTask(ctx context.Context, key string) (data []byte, version string, err error)

	// CommitTaskMeta writes next to key only when the object's current
	// version equals expectedVersion (ETag/If-Match ↔ R1 optimistic lock).
	// version is the new version token after the write (file backend:
	// content ETag of next — the same token a subsequent read-back or
	// StatMeta would report; R1 backend: the tasks.version the service
	// row carries after the commit). ErrTaskVersionConflict on mismatch
	// (no write); oss.ErrConditionalUnsupported when the storage backend
	// cannot guarantee a strict conditional write (callers surface 503 —
	// never an unconditional write).
	CommitTaskMeta(ctx context.Context, key string, next []byte, expectedVersion string) (version string, err error)

	// CreateTaskMeta commits the first creation of a task meta with strict
	// create-if-absent semantics (If-None-Match: *). An existing object is
	// ErrTaskVersionConflict (callers surface 409 and re-read the existing
	// record). This differs from StoreCandidateBlob: meta carries identity,
	// so "existing wins" idempotency would silently swallow a concurrent
	// create, while content-addressed blobs must converge. version is the
	// new version token after the write (file backend: content ETag of
	// data; R1 backend: the tasks.version the created row carries).
	CreateTaskMeta(ctx context.Context, key string, data []byte) (version string, err error)

	// ExistsTask reports whether a task record exists at key. File backend:
	// object presence (the create-path pre-check and the key-resolution
	// probes that walk the team prefixes). R1 backend: service row presence
	// with team attribution enforced — the record exists at key iff the row
	// exists AND row.team_id matches the key's team segment (a
	// teams/<team>/... key requires the row's team_id == <team>; the
	// global-scope shared/tasks/... key requires the row to be team-less).
	// An id-only probe would hit every candidate prefix and key resolution
	// would always end ambiguous. os.ErrNotExist-style absence resolves to
	// exists=false with a nil error.
	ExistsTask(ctx context.Context, key string) (exists bool, err error)

	// StoreCandidateBlob persists an immutable candidate/report/spec blob
	// with create-if-absent semantics: when key already exists the existing
	// object wins (retry idempotency — AGENTS.md rule 3) and created=false
	// with the existing object's version. created=true when this call
	// landed the write.
	StoreCandidateBlob(ctx context.Context, key string, data []byte) (created bool, version string, err error)

	// ReadBlob reads an object back by key (blob read-back verification and
	// task resource reads).
	ReadBlob(ctx context.Context, key string) ([]byte, error)

	// ListTaskDocs enumerates the task state documents attributed to one
	// storage team (the recovery discovery face, the recovery cutover). File backend: the
	// meta.json objects under teams/{team}/shared/tasks/ — the classic
	// discovery scan (an empty teamID is the global-scope shared/tasks/).
	// R1 backend: the service task rows attributed to the team
	// (GET /internal/v1/tasks?team_id=), reconstructed into protocol
	// documents exactly as ReadTask rebuilds a single row. Version is the
	// document's domain CAS token (file: content ETag; R1: tasks.version).
	ListTaskDocs(ctx context.Context, teamID string) ([]TaskDocRef, error)
}

// TaskDocRef is one task state document returned by ListTaskDocs: the
// protocol meta key, the document bytes, and the domain version token.
type TaskDocRef struct {
	Key     string
	Data    []byte
	Version string
}

// fileTaskStateBackend is the existing OSS meta.json ETag/If-Match CAS logic
// moved behind the interface unchanged (task/v1 design "现有 OSS meta.json
// CAS 逻辑原样搬入"). It is the default and the rollback target.
//
// The storage client is held as an accessor and resolved at call time, not
// captured by value at construction: ProjectHandler keeps h.oss as its
// storage field and its fault-injection tests swap h.oss AFTER construction,
// so the task-state path must address the same store as the handler's
// keep-direct surface. In production h.oss is stable for the process
// lifetime, so the accessor is a no-op indirection there.
type fileTaskStateBackend struct {
	client func() oss.StorageClient
}

// newFileTaskStateBackend wraps a fixed StorageClient in the file backend
// (app.go wiring + unit tests pass a client that never changes).
func newFileTaskStateBackend(sc oss.StorageClient) *fileTaskStateBackend {
	return &fileTaskStateBackend{client: func() oss.StorageClient { return sc }}
}

// newLiveFileTaskStateBackend binds the backend to a client accessor that is
// resolved at call time (ProjectHandler passes h.oss).
func newLiveFileTaskStateBackend(accessor func() oss.StorageClient) *fileTaskStateBackend {
	return &fileTaskStateBackend{client: accessor}
}

func (b *fileTaskStateBackend) ReadTask(ctx context.Context, key string) ([]byte, string, error) {
	sc := b.client()
	data, err := sc.GetObject(ctx, key)
	if err != nil {
		return nil, "", err
	}
	return data, contentETag(data), nil
}

func (b *fileTaskStateBackend) CommitTaskMeta(ctx context.Context, key string, next []byte, expectedVersion string) (string, error) {
	sc := b.client()
	strict, ok := sc.(conditionalWriter)
	if !ok {
		// Same guarantee as the legacy commit path: a backend whose If-Match
		// can degrade to compare-then-put is rejected, never downgraded.
		return "", oss.ErrConditionalUnsupported
	}
	if err := strict.PutObjectIfMatchStrict(ctx, key, next, expectedVersion); err != nil {
		if errors.Is(err, oss.ErrPreconditionFailed) {
			return "", ErrTaskVersionConflict
		}
		return "", err
	}
	// The committed object's ETag is the content ETag of next (MinIO
	// single-part PutObject semantics) — the same value the handler's
	// read-back/StatMeta confirmation used to fetch separately.
	return contentETag(next), nil
}

func (b *fileTaskStateBackend) CreateTaskMeta(ctx context.Context, key string, data []byte) (string, error) {
	sc := b.client()
	creator, ok := sc.(createIfAbsentWriter)
	if !ok {
		return "", oss.ErrConditionalUnsupported
	}
	if err := creator.PutObjectIfNoneMatchStrict(ctx, key, data); err != nil {
		if errors.Is(err, oss.ErrPreconditionFailed) {
			return "", ErrTaskVersionConflict
		}
		return "", err
	}
	// The created object's ETag is the content ETag of data — the same
	// value the handler's post-create StatMeta confirmation used to fetch.
	return contentETag(data), nil
}

// ExistsTask probes the object's presence with the same client the rest of
// the file backend addresses (stat is read-only and never mutates state).
func (b *fileTaskStateBackend) ExistsTask(ctx context.Context, key string) (bool, error) {
	_, err := b.client().StatMeta(ctx, key)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (b *fileTaskStateBackend) StoreCandidateBlob(ctx context.Context, key string, data []byte) (bool, string, error) {
	sc := b.client()
	creator, ok := sc.(createIfAbsentWriter)
	if !ok {
		return false, "", oss.ErrConditionalUnsupported
	}
	if err := creator.PutObjectIfNoneMatchStrict(ctx, key, data); err != nil {
		if !errors.Is(err, oss.ErrPreconditionFailed) {
			return false, "", err
		}
		// Key already exists: the existing object wins (retry idempotency).
		existing, rerr := sc.GetObject(ctx, key)
		if rerr != nil {
			return false, "", rerr
		}
		return false, contentETag(existing), nil
	}
	return true, contentETag(data), nil
}

func (b *fileTaskStateBackend) ReadBlob(ctx context.Context, key string) ([]byte, error) {
	return b.client().GetObject(ctx, key)
}

// ListTaskDocs is the classic recovery discovery scan behind the interface:
// enumerate the meta.json objects of one team scope and read each back
// (the recovery cutover moved the scan out of TaskRecoveryHandler so both backends expose
// the same discovery face).
func (b *fileTaskStateBackend) ListTaskDocs(ctx context.Context, teamID string) ([]TaskDocRef, error) {
	sc := b.client()
	prefix := "shared/tasks/"
	if teamID != "" {
		prefix = "teams/" + teamID + "/shared/tasks/"
	}
	children, err := sc.ListObjects(ctx, prefix)
	if err != nil {
		return nil, err
	}
	refs := []TaskDocRef{}
	for _, child := range children {
		key, ok := metaKeyFromListResult(prefix, child)
		if !ok {
			continue
		}
		data, err := sc.GetObject(ctx, key)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		refs = append(refs, TaskDocRef{Key: key, Data: data, Version: contentETag(data)})
	}
	return refs, nil
}

// NewTaskStateBackend builds the backend selected by the
// AGENTTEAMS_TASKFORGE_TASK_V1_BACKEND value. Exported so app wiring can
// fail startup on an invalid value before the HTTP server is constructed.
// "file" is the default and the rollback target; "r1" maps the five
// primitives onto the task service REST surface and requires r1deps
// (taskforge client + claims audience) — an "r1" selection without wired
// dependencies fails startup so a misconfigured deployment never runs
// half-cutover.
func NewTaskStateBackend(name string, sc oss.StorageClient, r1deps *R1Dependencies) (TaskStateBackend, error) {
	return taskStateBackendFromName(name, sc, r1deps)
}

// normalizeTaskStateBackendName is the single case/whitespace normalization
// shared by backend construction and the ServerDeps.TaskStateBackendIsR1
// route-ownership decision. A raw " R1 " must select the R1 backend and keep
// POST /api/v1/tasks on the protocol CreateTask handler.
func normalizeTaskStateBackendName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// TaskStateBackendNameIsR1 reports whether name selects the R1 task-state
// backend, using the same normalization as taskStateBackendFromName. The
// controller route-ownership switch must not disagree with backend selection
// on case or surrounding whitespace.
func TaskStateBackendNameIsR1(name string) bool {
	return normalizeTaskStateBackendName(name) == "r1"
}

func taskStateBackendFromName(name string, sc oss.StorageClient, r1deps *R1Dependencies) (TaskStateBackend, error) {
	switch normalizeTaskStateBackendName(name) {
	case "", "file":
		return newFileTaskStateBackend(sc), nil
	case "r1":
		if r1deps == nil || r1deps.Client == nil {
			return nil, errors.New("task/v1 backend \"r1\" requires wired taskforge client dependencies (server.R1Dependencies); wire it in app.go or keep AGENTTEAMS_TASKFORGE_TASK_V1_BACKEND=file")
		}
		return newR1TaskStateBackend(r1deps, sc), nil
	default:
		return nil, errors.New("invalid AGENTTEAMS_TASKFORGE_TASK_V1_BACKEND value \"" +
			name + "\" (valid: file, r1)")
	}
}
