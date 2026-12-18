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

func TestRecoveryReusesCapacityAfterDeletion(t *testing.T) {
	ctx := t.Context()
	store := ossfake.NewMemory()
	counted := &getCountingOSS{Memory: store}
	h := newProjectTestHandler(t, store)
	h.oss = counted
	key := func(i int) string { return fmt.Sprintf("shared/tasks/%04d/meta.json", i) }
	put := func(i int, body string) {
		t.Helper()
		if err := store.PutObject(ctx, key(i), []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	scan := func(want int64) {
		t.Helper()
		h.recoverTaskNotifications(ctx)
		if got := counted.gets.Swap(0); got != want {
			t.Fatalf("scan read %d objects, want %d", got, want)
		}
		if len(h.settledTaskVersions) > maxSettledTaskVersions {
			t.Fatal("settled version cache grew past its limit")
		}
	}
	const settled = `{"status":"completed"}`
	for i := 0; i < maxSettledTaskVersions; i++ {
		put(i, settled)
	}
	scan(maxSettledTaskVersions)
	scan(0)
	// Keep a live prefix spanning multiple pages. Replace the rest.
	for i := 500; i < maxSettledTaskVersions; i++ {
		if err := store.DeleteObject(ctx, key(i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 256; i++ {
		put(maxSettledTaskVersions+i, settled)
	}
	scan(256)
	scan(0)
	if h.settledTaskVersions[key(500)] != "" || h.settledTaskVersions[key(0)] == "" {
		t.Fatal("deleted task retained or live task evicted")
	}
	put(maxSettledTaskVersions, `{"task_notifications":{"done":{"status":"pending"}}}`)
	scan(1)
	scan(1)
	if h.settledTaskVersions[key(maxSettledTaskVersions)] != "" {
		t.Fatal("pending task occupied a settled slot")
	}
	put(maxSettledTaskVersions, settled)
	scan(1)
	scan(0)
}

type recoveryListHook struct {
	*getCountingOSS
	afterList func(string) error
}

func (s *recoveryListHook) ListObjectsRecursive(ctx context.Context, prefix, cursor string, limit int) ([]oss.ObjectInfo, string, error) {
	entries, next, err := s.Memory.ListObjectsRecursive(ctx, prefix, cursor, limit)
	if err == nil {
		err = s.afterList(cursor)
	}
	return entries, next, err
}

func TestRecoveryKeepsCacheAcrossInterruptedScans(t *testing.T) {
	for _, mode := range []string{"list error", "cancel", "overlap"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store := ossfake.NewMemory()
			counted := &getCountingOSS{Memory: store}
			h := newProjectTestHandler(t, store)
			h.oss = counted
			for i := 0; i < 201; i++ {
				if err := store.PutObject(ctx, fmt.Sprintf("shared/tasks/%03d/meta.json", i), []byte(`{}`)); err != nil {
					t.Fatal(err)
				}
			}
			h.recoverTaskNotifications(ctx)
			// Remove a key on the first page, then interrupt the last page.
			const key = "shared/tasks/000/meta.json"
			if err := store.DeleteObject(ctx, key); err != nil {
				t.Fatal(err)
			}
			if err := store.PutObject(ctx, "shared/tasks/new/meta.json", []byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			scanCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			triggered := false
			h.oss = &recoveryListHook{counted, func(cursor string) error {
				if cursor == "" || triggered {
					return nil
				}
				triggered = true
				switch mode {
				case "list error":
					return fmt.Errorf("page unavailable")
				case "cancel":
					cancel()
				case "overlap":
					// A newer scan sees a recreated key before this scan finishes.
					if err := store.PutObject(ctx, key, []byte(`{"status":"completed"}`)); err != nil {
						t.Fatal(err)
					}
					h.recoverTaskNotifications(ctx)
				}
				return nil
			}}
			h.recoverTaskNotifications(scanCtx)
			if !triggered || h.settledTaskVersions[key] == "" {
				t.Fatal("partial or older scan dropped a known version")
			}
			counted.gets.Store(0)
			h.recoverTaskNotifications(ctx)
			want := int64(1)
			if mode == "overlap" {
				want = 0
			}
			if got := counted.gets.Load(); got != want {
				t.Fatalf("next complete scan read %d objects, want %d", got, want)
			}
			if (h.settledTaskVersions[key] != "") != (mode == "overlap") {
				t.Fatal("complete scan did not track the current task set")
			}
		})
	}
}
