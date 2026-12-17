package reme

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeWorkspaceStore is the object-storage seam used by sync tests: it serves
// ETags from the stored content (MD5, like a single-PUT S3 object) and records
// every PutObject.
type fakeWorkspaceStore struct {
	mu     sync.Mutex
	remote map[string][]byte
	puts   []string
}

func newFakeWorkspaceStore() *fakeWorkspaceStore {
	return &fakeWorkspaceStore{remote: map[string][]byte{}}
}

func (f *fakeWorkspaceStore) ListObjects(_ context.Context, prefix string) ([]WorkspaceObject, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]WorkspaceObject, 0, len(f.remote))
	for k, v := range f.remote {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		sum := md5.Sum(v)
		out = append(out, WorkspaceObject{Key: k, ETag: `"` + hex.EncodeToString(sum[:]) + `"`})
	}
	return out, nil
}

func (f *fakeWorkspaceStore) PutObject(_ context.Context, key string, content []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.remote[key] = append([]byte(nil), content...)
	f.puts = append(f.puts, key)
	return nil
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceSyncUploadsMemoryAndDigestMarkdown(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "memory", "2026-12-17.md"), "# note")
	writeFile(t, filepath.Join(ws, "memory", "sub", "detail.md"), "detail")
	writeFile(t, filepath.Join(ws, "digest", "summary.md"), "summary")
	writeFile(t, filepath.Join(ws, "memory", "state.db"), "not markdown")
	writeFile(t, filepath.Join(ws, "metadata", "state.md"), "runtime local")
	writeFile(t, filepath.Join(ws, "logs", "run.md"), "runtime local")

	row := &AgentConfig{AgentID: "agent-a", WorkspaceDir: ws, Status: StatusRunning, Version: 1}
	store := newFakeStore(row)
	objects := newFakeWorkspaceStore()
	s := NewWorkspaceSyncer(store, objects, "", nil)

	uploaded, err := s.SyncOnce(context.Background())
	if err != nil {
		t.Fatalf("SyncOnce: %v", err)
	}
	if uploaded != 3 {
		t.Fatalf("uploaded = %d, want 3", uploaded)
	}
	for _, key := range []string{
		"agents/agent-a/memory/2026-12-17.md",
		"agents/agent-a/memory/sub/detail.md",
		"agents/agent-a/digest/summary.md",
	} {
		if _, ok := objects.remote[key]; !ok {
			t.Errorf("missing object %s (have %v)", key, objects.puts)
		}
	}
	if len(objects.puts) != 3 {
		t.Fatalf("puts = %v", objects.puts)
	}
	for _, banned := range []string{"state.db", "metadata/state.md", "logs/run.md"} {
		for _, key := range objects.puts {
			if strings.Contains(key, banned) {
				t.Errorf("uploaded runtime-local file %s", key)
			}
		}
	}
	if row.S3Generation != 1 {
		t.Fatalf("s3_generation = %d, want 1", row.S3Generation)
	}
}

func TestWorkspaceSyncIsIncremental(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "memory", "a.md"), "one")
	row := &AgentConfig{AgentID: "agent-a", WorkspaceDir: ws, Status: StatusRunning, Version: 1}
	store := newFakeStore(row)
	objects := newFakeWorkspaceStore()
	s := NewWorkspaceSyncer(store, objects, "", nil)

	if _, err := s.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Unchanged round: nothing uploaded, generation unchanged.
	if n, err := s.SyncOnce(context.Background()); err != nil || n != 0 {
		t.Fatalf("second round uploaded=%d err=%v, want 0/nil", n, err)
	}
	if row.S3Generation != 1 {
		t.Fatalf("s3_generation = %d after unchanged round, want 1", row.S3Generation)
	}
	// One edited file: exactly that object is uploaded again.
	writeFile(t, filepath.Join(ws, "memory", "a.md"), "two")
	if n, err := s.SyncOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("edited round uploaded=%d err=%v, want 1/nil", n, err)
	}
	if row.S3Generation != 2 {
		t.Fatalf("s3_generation = %d after change, want 2", row.S3Generation)
	}
}

func TestWorkspaceSyncSkipsInactiveAgents(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "memory", "a.md"), "one")
	store := newFakeStore(
		&AgentConfig{AgentID: "provisioned", WorkspaceDir: ws, Status: StatusProvisioned, Version: 1},
		&AgentConfig{AgentID: "degraded", WorkspaceDir: ws, Status: StatusDegraded, Version: 1},
		&AgentConfig{AgentID: "reclaimed", WorkspaceDir: ws, Status: StatusReclaimed, Version: 1},
	)
	objects := newFakeWorkspaceStore()
	s := NewWorkspaceSyncer(store, objects, "", nil)
	if _, err := s.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(objects.puts) != 1 || objects.puts[0] != "agents/reclaimed/memory/a.md" {
		t.Fatalf("puts = %v, want only the reclaimed agent", objects.puts)
	}
}

func TestWorkspaceSyncHonoursKeyPrefix(t *testing.T) {
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "digest", "d.md"), "x")
	row := &AgentConfig{AgentID: "agent-p", WorkspaceDir: ws, Status: StatusRunning, Version: 1}
	s := NewWorkspaceSyncer(newFakeStore(row), newFakeWorkspaceStore(), "tenant/", nil)
	objects := newFakeWorkspaceStore()
	s.Objects = objects
	if _, err := s.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(objects.puts) != 1 || objects.puts[0] != "tenant/agents/agent-p/digest/d.md" {
		t.Fatalf("puts = %v", objects.puts)
	}
}
