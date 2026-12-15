package server

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

type recoveryVersionOverride struct {
	*getCountingOSS
	etag string
}

func TestRecoveryConcurrentScans(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	h := newProjectTestHandler(t, store)
	if err := store.PutObject(ctx, "shared/tasks/example/meta.json", []byte(`{"task_notifications":{}}`)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.recoverTaskNotifications(ctx)
		}()
	}
	wg.Wait()
}

func TestRecoveryRemainsEffectiveAtCacheCapacity(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	counted := &getCountingOSS{Memory: store}
	h := newProjectTestHandler(t, store)
	h.oss = counted
	for i := 0; i < 4097; i++ {
		key := fmt.Sprintf("shared/tasks/%04d/meta.json", i)
		if err := store.PutObject(ctx, key, []byte(`{"task_notifications":{}}`)); err != nil {
			t.Fatal(err)
		}
	}
	h.recoverTaskNotifications(ctx)
	counted.gets.Store(0)
	h.recoverTaskNotifications(ctx)
	if got := counted.gets.Load(); got != 1 {
		t.Fatalf("second scan of 4097 tasks read %d objects, want 1", got)
	}
}

func (s *recoveryVersionOverride) ListObjectsRecursive(ctx context.Context, prefix, startAfter string, limit int) ([]oss.ObjectInfo, string, error) {
	entries, next, err := s.Memory.ListObjectsRecursive(ctx, prefix, startAfter, limit)
	for i := range entries {
		entries[i].ETag = s.etag
	}
	return entries, next, err
}

func TestRecoverySkipsOnlyUnchangedSettledTasks(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	counted := &getCountingOSS{Memory: store}
	h := newProjectTestHandler(t, store)
	h.oss = counted
	key := "shared/tasks/example/meta.json"
	if err := store.PutObject(ctx, key, []byte(`{"task_id":"example","status":"completed","task_notifications":{}}`)); err != nil {
		t.Fatal(err)
	}
	h.recoverTaskNotifications(ctx)
	if got := counted.gets.Swap(0); got != 1 {
		t.Fatalf("first scan read %d objects, want 1", got)
	}
	h.recoverTaskNotifications(ctx)
	if got := counted.gets.Swap(0); got != 0 {
		t.Fatalf("unchanged settled task required %d reads, want 0", got)
	}
	restarted := newProjectTestHandler(t, store)
	restarted.oss = counted
	restarted.recoverTaskNotifications(ctx)
	if got := counted.gets.Swap(0); got != 1 {
		t.Fatalf("first scan after restart read %d objects, want 1", got)
	}
	if err := store.PutObject(ctx, key, []byte(`{"task_id":"example","status":"completed","task_notifications":{"done":{"status":"pending"}}}`)); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		h.recoverTaskNotifications(ctx)
		if got := counted.gets.Swap(0); got != 1 {
			t.Fatalf("pending task scan %d read %d objects, want 1", attempt, got)
		}
	}
}

func TestRecoveryReadsWhenListingVersionIsUnverifiable(t *testing.T) {
	for _, etag := range []string{"", "00000000000000000000000000000000"} {
		t.Run(etag, func(t *testing.T) {
			ctx := context.Background()
			store := ossfake.NewMemory()
			counted := &getCountingOSS{Memory: store}
			h := newProjectTestHandler(t, store)
			h.oss = &recoveryVersionOverride{getCountingOSS: counted, etag: etag}
			if err := store.PutObject(ctx, "shared/tasks/example/meta.json", []byte(`{"task_notifications":{}}`)); err != nil {
				t.Fatal(err)
			}
			for attempt := 0; attempt < 2; attempt++ {
				h.recoverTaskNotifications(ctx)
				if got := counted.gets.Swap(0); got != 1 {
					t.Fatalf("unversioned task scan %d read %d objects, want 1", attempt, got)
				}
			}
		})
	}
}

func TestRecoverySkipsMissingNotificationsButRechecksMalformedValues(t *testing.T) {
	ctx := t.Context()
	store := ossfake.NewMemory()
	counted := &getCountingOSS{Memory: store}
	h := newProjectTestHandler(t, store)
	h.oss = counted
	for i := 0; i < 256; i++ {
		key := fmt.Sprintf("shared/tasks/%04d/meta.json", i)
		if err := store.PutObject(ctx, key, []byte(`{"status":"completed"}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.PutObject(ctx, "shared/tasks/broken/meta.json", []byte(`{"task_notifications":[]}`)); err != nil {
		t.Fatal(err)
	}
	h.recoverTaskNotifications(ctx)
	if got := counted.gets.Swap(0); got != 257 {
		t.Fatalf("first scan read %d objects, want 257", got)
	}
	h.recoverTaskNotifications(ctx)
	if got := counted.gets.Load(); got != 1 {
		t.Fatalf("second scan read %d objects, want only the malformed record", got)
	}
}
