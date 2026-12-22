// TaskStateBackend — file backend unit tests (task/v1 design, S3).
//
// These tests pin the fileBackend contract that the R1 backend must
// match byte-for-byte at the handler level: version token = MD5 ETag of
// the stored content, CAS conflict = ErrTaskVersionConflict (409 at the
// HTTP layer, never a blind retry), unsupported conditional writes =
// oss.ErrConditionalUnsupported (503, never an unconditional write), and
// StoreCandidateBlob create-if-absent idempotency (existing object wins —
// AGENTS.md rule 3 retry semantics). The object payloads are opaque
// byte strings: the file backend never parses them.
package server

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// taskStateMemoryStore is an in-memory oss.StorageClient. It deliberately
// does NOT implement conditionalWriter/createIfAbsentWriter: it stands in
// for a weak storage backend, which is exactly what the
// ErrConditionalUnsupported tests need.
type taskStateMemoryStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newTaskStateMemoryStore() *taskStateMemoryStore {
	return &taskStateMemoryStore{objects: map[string][]byte{}}
}

func (s *taskStateMemoryStore) store(key string, data []byte) {
	cp := make([]byte, len(data))
	copy(cp, data)
	s.objects[key] = cp
}

func (s *taskStateMemoryStore) GetObject(_ context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp, nil
}

func (s *taskStateMemoryStore) PutObject(_ context.Context, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.store(key, data)
	return nil
}

func (s *taskStateMemoryStore) PutObjectIfMatch(_ context.Context, key string, data []byte, matchETag string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.objects[key]
	if !ok || matchETag == "" || contentETag(stored) != matchETag {
		return oss.ErrPreconditionFailed
	}
	s.store(key, data)
	return nil
}

func (s *taskStateMemoryStore) PutObjectIfMatchWithType(_ context.Context, key string, data []byte, _, matchETag string) error {
	return s.PutObjectIfMatch(context.Background(), key, data, matchETag)
}

func (s *taskStateMemoryStore) PutObjectIfAbsent(_ context.Context, key string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.objects[key]; ok {
		return oss.ErrPreconditionFailed
	}
	s.store(key, data)
	return nil
}

func (s *taskStateMemoryStore) PutFile(_ context.Context, _, _ string) error {
	return errors.New("taskStateMemoryStore: PutFile not supported")
}

func (s *taskStateMemoryStore) Stat(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.objects[key]; !ok {
		return os.ErrNotExist
	}
	return nil
}

func (s *taskStateMemoryStore) StatMeta(_ context.Context, key string) (oss.ObjectMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[key]
	if !ok {
		return oss.ObjectMeta{}, os.ErrNotExist
	}
	return oss.ObjectMeta{Size: int64(len(data)), ETag: contentETag(data)}, nil
}

func (s *taskStateMemoryStore) DeleteObject(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}

func (s *taskStateMemoryStore) Mirror(context.Context, string, string, oss.MirrorOptions) error {
	return errors.New("taskStateMemoryStore: Mirror not supported")
}

func (s *taskStateMemoryStore) ListObjects(_ context.Context, prefix string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := []string{}
	for key := range s.objects {
		if strings.HasPrefix(key, prefix) {
			names = append(names, strings.TrimPrefix(key, prefix))
		}
	}
	return names, nil
}

func (s *taskStateMemoryStore) DeletePrefix(_ context.Context, prefix string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.objects {
		if strings.HasPrefix(key, prefix) {
			delete(s.objects, key)
		}
	}
	return nil
}

func (s *taskStateMemoryStore) listInfos(prefix string) []oss.ObjectInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	infos := []oss.ObjectInfo{}
	for key, data := range s.objects {
		if strings.HasPrefix(key, prefix) {
			infos = append(infos, oss.ObjectInfo{
				Name: strings.TrimPrefix(key, prefix),
				Size: int64(len(data)),
				ETag: contentETag(data),
			})
		}
	}
	return infos
}

func (s *taskStateMemoryStore) ListObjectsDetailed(_ context.Context, prefix string) ([]oss.ObjectInfo, error) {
	return s.listInfos(prefix), nil
}

func (s *taskStateMemoryStore) ListObjectsRecursive(_ context.Context, prefix, _ string, _ int) ([]oss.ObjectInfo, string, error) {
	return s.listInfos(prefix), "", nil
}

// taskStateStrictOSS is the same store plus the strict conditional-write
// capability — the shape of a MinIO client, which is what production
// fileBackend runs against.
type taskStateStrictOSS struct {
	*taskStateMemoryStore
	strictMatchCalls  int
	strictAbsentCalls int
}

func newTaskStateStrictOSS() *taskStateStrictOSS {
	return &taskStateStrictOSS{taskStateMemoryStore: newTaskStateMemoryStore()}
}

func (s *taskStateStrictOSS) PutObjectIfMatchStrict(ctx context.Context, key string, data []byte, matchETag string) error {
	s.strictMatchCalls++
	return s.PutObjectIfMatch(ctx, key, data, matchETag)
}

func (s *taskStateStrictOSS) PutObjectIfNoneMatchStrict(ctx context.Context, key string, data []byte) error {
	s.strictAbsentCalls++
	return s.PutObjectIfAbsent(ctx, key, data)
}

func TestNewTaskStateBackendSelection(t *testing.T) {
	store := newTaskStateMemoryStore()
	for _, name := range []string{"", "file", "FILE", "  file  "} {
		backend, err := NewTaskStateBackend(name, store, nil)
		if err != nil {
			t.Fatalf("backend %q: unexpected error: %v", name, err)
		}
		if _, ok := backend.(*fileTaskStateBackend); !ok {
			t.Fatalf("backend %q: got %T, want *fileTaskStateBackend", name, backend)
		}
	}
	// r1 without wired dependencies fails startup: an half-cutover
	// deployment (r1 selected but no taskforge client) must never run.
	if _, err := NewTaskStateBackend("r1", store, nil); err == nil || !strings.Contains(err.Error(), "requires wired") {
		t.Fatalf("backend r1 (unwired): want wired-deps error, got %v", err)
	}
	// r1 with a taskforge client constructs (primitives are exercised
	// against the live service at cutover time,).
	cl, err := taskforge.NewClient("http://127.0.0.1:1", "test-secret")
	if err != nil {
		t.Fatalf("taskforge.NewClient: %v", err)
	}
	backend, err := NewTaskStateBackend("r1", store, &R1Dependencies{Client: cl, Audience: "agentteams-service"})
	if err != nil {
		t.Fatalf("backend r1 (wired): unexpected error: %v", err)
	}
	if _, ok := backend.(*r1TaskStateBackend); !ok {
		t.Fatalf("backend r1: got %T, want *r1TaskStateBackend", backend)
	}
	if _, err := NewTaskStateBackend("bogus", store, nil); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("backend bogus: want invalid-value error, got %v", err)
	}
}

func TestTaskStateBackendNameIsR1(t *testing.T) {
	for _, name := range []string{"r1", "R1", " r1 ", "\tr1", "\tR1\n", " r1"} {
		if !TaskStateBackendNameIsR1(name) {
			t.Fatalf("TaskStateBackendNameIsR1(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "file", "FILE", "r1 extra", "r10", "r 1"} {
		if TaskStateBackendNameIsR1(name) {
			t.Fatalf("TaskStateBackendNameIsR1(%q) = true, want false", name)
		}
	}
}

func TestFileBackendReadTask(t *testing.T) {
	store := newTaskStateMemoryStore()
	backend := newFileTaskStateBackend(store)
	ctx := context.Background()
	key := "teams/a/shared/tasks/t-1/meta.json"
	body := []byte("task-meta-body-v1")
	if err := store.PutObject(ctx, key, body); err != nil {
		t.Fatal(err)
	}
	data, version, err := backend.ReadTask(ctx, key)
	if err != nil {
		t.Fatalf("ReadTask: %v", err)
	}
	if string(data) != string(body) {
		t.Fatalf("ReadTask data = %q, want %q", data, body)
	}
	if version != contentETag(body) {
		t.Fatalf("ReadTask version = %q, want %q (MD5 ETag of content)", version, contentETag(body))
	}
}

func TestFileBackendReadTaskMissing(t *testing.T) {
	backend := newFileTaskStateBackend(newTaskStateMemoryStore())
	_, _, err := backend.ReadTask(context.Background(), "missing/meta.json")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadTask missing key: want os.ErrNotExist, got %v", err)
	}
}

func TestFileBackendCommitTaskMetaSuccess(t *testing.T) {
	store := newTaskStateStrictOSS()
	backend := newFileTaskStateBackend(store)
	ctx := context.Background()
	key := "teams/a/shared/tasks/t-1/meta.json"
	current := []byte("status=in_progress")
	next := []byte("status=submitted")
	if err := store.PutObject(ctx, key, current); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.CommitTaskMeta(ctx, key, next, contentETag(current)); err != nil {
		t.Fatalf("CommitTaskMeta (matching version): %v", err)
	}
	got, err := store.GetObject(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(next) {
		t.Fatalf("stored = %q, want %q", got, next)
	}
	if store.strictMatchCalls != 1 {
		t.Fatalf("strict write calls = %d, want 1 (strict path required)", store.strictMatchCalls)
	}
}

func TestFileBackendCommitTaskMetaConflict(t *testing.T) {
	store := newTaskStateStrictOSS()
	backend := newFileTaskStateBackend(store)
	ctx := context.Background()
	key := "teams/a/shared/tasks/t-1/meta.json"
	current := []byte("status=in_progress")
	if err := store.PutObject(ctx, key, current); err != nil {
		t.Fatal(err)
	}
	_, err := backend.CommitTaskMeta(ctx, key, []byte("status=submitted"), "stale-version")
	if !errors.Is(err, ErrTaskVersionConflict) {
		t.Fatalf("CommitTaskMeta (stale version): want ErrTaskVersionConflict, got %v", err)
	}
	got, _ := store.GetObject(ctx, key)
	if string(got) != string(current) {
		t.Fatalf("object mutated on conflict: %q", got)
	}
}

func TestFileBackendCommitTaskMetaUnsupported(t *testing.T) {
	// The bare memory store has no PutObjectIfMatchStrict: the backend must
	// refuse with oss.ErrConditionalUnsupported (503 at the handler), never
	// fall back to an unconditional write.
	backend := newFileTaskStateBackend(newTaskStateMemoryStore())
	_, err := backend.CommitTaskMeta(context.Background(), "k/meta.json", []byte("x"), "v")
	if !errors.Is(err, oss.ErrConditionalUnsupported) {
		t.Fatalf("want oss.ErrConditionalUnsupported, got %v", err)
	}
}

func TestFileBackendStoreCandidateBlobNew(t *testing.T) {
	store := newTaskStateStrictOSS()
	backend := newFileTaskStateBackend(store)
	ctx := context.Background()
	blob := "teams/a/shared/tasks/t-1/artifacts/deadbeef"
	data := []byte("report body")
	created, version, err := backend.StoreCandidateBlob(ctx, blob, data)
	if err != nil {
		t.Fatalf("StoreCandidateBlob: %v", err)
	}
	if !created {
		t.Fatal("StoreCandidateBlob on empty key: want created=true")
	}
	if version != contentETag(data) {
		t.Fatalf("version = %q, want %q", version, contentETag(data))
	}
	got, err := store.GetObject(ctx, blob)
	if err != nil || string(got) != string(data) {
		t.Fatalf("stored blob = %q (err %v), want %q", got, err, data)
	}
	if store.strictAbsentCalls != 1 {
		t.Fatalf("strict create-if-absent calls = %d, want 1", store.strictAbsentCalls)
	}
}

func TestFileBackendStoreCandidateBlobExistingWins(t *testing.T) {
	store := newTaskStateStrictOSS()
	backend := newFileTaskStateBackend(store)
	ctx := context.Background()
	blob := "teams/a/shared/tasks/t-1/artifacts/deadbeef"
	existing := []byte("original report")
	if err := store.PutObject(ctx, blob, existing); err != nil {
		t.Fatal(err)
	}
	created, version, err := backend.StoreCandidateBlob(ctx, blob, []byte("changed report"))
	if err != nil {
		t.Fatalf("StoreCandidateBlob (existing): %v", err)
	}
	if created {
		t.Fatal("existing object: want created=false (idempotent retry, existing wins)")
	}
	if version != contentETag(existing) {
		t.Fatalf("version = %q, want existing object version %q", version, contentETag(existing))
	}
	got, _ := store.GetObject(ctx, blob)
	if string(got) != string(existing) {
		t.Fatalf("existing object was overwritten: %q", got)
	}
}

func TestFileBackendStoreCandidateBlobUnsupported(t *testing.T) {
	backend := newFileTaskStateBackend(newTaskStateMemoryStore())
	_, _, err := backend.StoreCandidateBlob(context.Background(), "k/blob", []byte("x"))
	if !errors.Is(err, oss.ErrConditionalUnsupported) {
		t.Fatalf("want oss.ErrConditionalUnsupported, got %v", err)
	}
}

func TestFileBackendReadBlob(t *testing.T) {
	store := newTaskStateMemoryStore()
	backend := newFileTaskStateBackend(store)
	ctx := context.Background()
	data := []byte("spec content")
	if err := store.PutObject(ctx, "teams/a/shared/tasks/t-1/spec.md", data); err != nil {
		t.Fatal(err)
	}
	got, err := backend.ReadBlob(ctx, "teams/a/shared/tasks/t-1/spec.md")
	if err != nil || string(got) != string(data) {
		t.Fatalf("ReadBlob = %q (err %v), want %q", got, err, data)
	}
	if _, err := backend.ReadBlob(ctx, "teams/a/shared/tasks/none/spec.md"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadBlob missing: want os.ErrNotExist, got %v", err)
	}
}

func TestFileBackendCreateTaskMetaNew(t *testing.T) {
	store := newTaskStateStrictOSS()
	backend := newFileTaskStateBackend(store)
	ctx := context.Background()
	key := "teams/a/shared/tasks/new/meta.json"
	body := []byte("task-meta-body-v1")
	if _, err := backend.CreateTaskMeta(ctx, key, body); err != nil {
		t.Fatalf("CreateTaskMeta (new): %v", err)
	}
	got, err := store.GetObject(ctx, key)
	if err != nil || string(got) != string(body) {
		t.Fatalf("created meta = %q (err %v), want %q", got, err, body)
	}
	if store.strictAbsentCalls != 1 {
		t.Fatalf("strict create-if-absent calls = %d, want 1", store.strictAbsentCalls)
	}
}

func TestFileBackendCreateTaskMetaConflict(t *testing.T) {
	store := newTaskStateStrictOSS()
	backend := newFileTaskStateBackend(store)
	ctx := context.Background()
	key := "teams/a/shared/tasks/existing/meta.json"
	existing := []byte("existing meta body")
	if err := store.PutObject(ctx, key, existing); err != nil {
		t.Fatal(err)
	}
	_, err := backend.CreateTaskMeta(ctx, key, []byte("other meta body"))
	if !errors.Is(err, ErrTaskVersionConflict) {
		t.Fatalf("CreateTaskMeta (existing): want ErrTaskVersionConflict, got %v", err)
	}
	got, _ := store.GetObject(ctx, key)
	if string(got) != string(existing) {
		t.Fatalf("existing meta was overwritten: %q", got)
	}
}

func TestFileBackendCreateTaskMetaUnsupported(t *testing.T) {
	backend := newFileTaskStateBackend(newTaskStateMemoryStore())
	_, err := backend.CreateTaskMeta(context.Background(), "k/meta.json", []byte("x"))
	if !errors.Is(err, oss.ErrConditionalUnsupported) {
		t.Fatalf("want oss.ErrConditionalUnsupported, got %v", err)
	}
}
