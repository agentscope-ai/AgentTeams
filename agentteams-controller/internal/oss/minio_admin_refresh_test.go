package oss

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/util/cache"
	clocktesting "k8s.io/utils/clock/testing"
)

func TestMinIORefreshReappliesAfterDrift(t *testing.T) {
	c, log := newFakeMCClient(t, "minio")
	clock := clocktesting.NewFakeClock(time.Now())
	c.recent = cache.NewLRUExpireCacheWithClock(16, clock)
	ctx := WithStorageRefresh(t.Context())
	req := PolicyRequest{WorkerName: "leader", TeamName: "alpha"}
	refresh := func() {
		t.Helper()
		if err := c.EnsureUser(ctx, "leader", "password"); err != nil {
			t.Fatal(err)
		}
		if err := c.EnsurePolicy(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	dir := os.Getenv("FAKE_MC_STATE")
	names := []string{"user-leader", "policy-worker-leader.json", "att-worker-leader-leader"}
	original := map[string]string{}
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		original[name] = string(b)
	}
	clock.Step(20 * time.Second)
	refresh()
	if got := len(readCalls(t, log)); got != 4 {
		t.Fatalf("unchanged refresh: %d commands, want alias plus 3 writes", got)
	}
	for _, name := range names {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	clock.Step(11 * time.Second)
	refresh()
	for _, name := range names {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != original[name] {
			t.Fatalf("%s not restored: %v", name, err)
		}
	}
	if err := c.DeleteUser(ctx, "leader"); err != nil {
		t.Fatal(err)
	}
	refresh()
	if got := countCalls(readCalls(t, log), "admin user add"); got != 3 {
		t.Fatalf("got %d user writes, want 3", got)
	}
}

func TestMinIOConcurrentRefreshAndChanges(t *testing.T) {
	c, log := newFakeMCClient(t, "rustfs")
	ctx := WithStorageRefresh(t.Context())
	req := PolicyRequest{WorkerName: "leader", TeamName: "alpha"}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := c.EnsureUser(ctx, "leader", "password"); err != nil {
				t.Error(err)
			}
			if err := c.EnsurePolicy(ctx, req); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := len(readCalls(t, log)); got != 4 {
		t.Fatalf("concurrent refresh invoked %d commands, want 4", got)
	}
	if err := c.EnsureUser(ctx, "leader", "rotated"); err != nil {
		t.Fatal(err)
	}
	if err := c.EnsurePolicy(ctx, req); err != nil {
		t.Fatal(err)
	}
	req.TeamName = "beta"
	if err := c.EnsurePolicy(ctx, req); err != nil {
		t.Fatal(err)
	}
	req.ProtectWorkspacePrompt = true
	if err := c.EnsurePolicy(ctx, req); err != nil {
		t.Fatal(err)
	}
	calls := readCalls(t, log)
	if countCalls(calls, "admin user add") != 2 || countCalls(calls, "admin policy attach") != 4 {
		t.Fatal("changed credential, membership or prompt protection was skipped")
	}
}

func TestMinIORefreshRetriesPartialPolicyFailure(t *testing.T) {
	c, log := newFakeMCClient(t, "rustfs")
	ctx := WithStorageRefresh(t.Context())
	req := PolicyRequest{WorkerName: "leader", TeamName: "alpha"}
	if err := c.EnsureUser(ctx, "leader", "password"); err != nil {
		t.Fatal(err)
	}
	if err := c.EnsurePolicy(ctx, req); err != nil {
		t.Fatal(err)
	}
	original := c.config.MCBinary
	c.config.MCBinary = filepath.Join(t.TempDir(), "fail-attach")
	if err := os.WriteFile(c.config.MCBinary, []byte("#!/bin/sh\nif [ \"$3\" = attach ]; then exit 1; fi\nexec \"$REAL_MC\" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_MC", original)
	if err := c.EnsurePolicy(ctx, PolicyRequest{WorkerName: "leader", TeamName: "beta"}); err == nil {
		t.Fatal("expected attach failure")
	}
	c.config.MCBinary = original
	if err := c.EnsureUser(ctx, "leader", "password"); err != nil {
		t.Fatal(err)
	}
	if err := c.EnsurePolicy(ctx, req); err != nil {
		t.Fatal(err)
	}
	calls := readCalls(t, log)
	if countCalls(calls, "admin user add") != 2 || countCalls(calls, "admin policy create") != 3 || countCalls(calls, "admin policy attach") != 2 {
		t.Fatal("failed attachment left stale user or policy cache")
	}
}
