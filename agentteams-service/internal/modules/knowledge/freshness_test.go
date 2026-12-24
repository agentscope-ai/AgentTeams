package knowledge

import (
	"context"
	"testing"
	"time"
)

// freshness_test.go covers the projection freshness state machine (design
// 1412-02 §5.5): 60s active / 300s idle TTL, dirty marks, single-flight
// refresh, and the stale marker on scope reads.

func TestFreshnessUnknownScopeIsStale(t *testing.T) {
	src := NewDBSource(nil, nil, testLog())
	if !src.ScopeStale("human:h1") {
		t.Fatal("unknown scope must report stale")
	}
}

func TestFreshnessActiveAndIdleTTL(t *testing.T) {
	now := testNow
	src := NewDBSource(nil, nil, testLog())
	src.Now = func() time.Time { return now }

	// active scope: read (noteAccess) + indexed now → active TTL 60s
	src.noteAccess("human:h1")
	src.recordIndexed("human:h1")
	if src.ScopeStale("human:h1") {
		t.Fatal("fresh right after recordIndexed")
	}
	now = testNow.Add(59 * time.Second)
	if src.ScopeStale("human:h1") {
		t.Fatal("active TTL: still fresh at 59s")
	}
	now = testNow.Add(61 * time.Second)
	if !src.ScopeStale("human:h1") {
		t.Fatal("active TTL: stale after 60s")
	}

	// idle scope: last access older than the active window; idle TTL 300s
	src2 := NewDBSource(nil, nil, testLog())
	now = testNow
	src2.Now = func() time.Time { return now }
	src2.noteAccess("human:h2")
	now = testNow.Add(6 * time.Minute)
	src2.recordIndexed("human:h2")
	now = testNow.Add(6*time.Minute + 61*time.Second)
	if src2.ScopeStale("human:h2") {
		t.Fatal("idle TTL: 61s is inside the 300s idle TTL")
	}
	now = testNow.Add(6*time.Minute + 299*time.Second)
	if src2.ScopeStale("human:h2") {
		t.Fatal("idle TTL: still fresh at 299s")
	}
	now = testNow.Add(6*time.Minute + 301*time.Second)
	if !src2.ScopeStale("human:h2") {
		t.Fatal("idle TTL: stale after 300s")
	}
}

func TestFreshnessDirtyMarksStale(t *testing.T) {
	src := NewDBSource(nil, nil, testLog())
	src.Now = func() time.Time { return testNow }
	src.recordIndexed("team:t1")
	if src.ScopeStale("team:t1") {
		t.Fatal("fresh after recordIndexed")
	}
	src.MarkScopeDirty("team:t1")
	if !src.ScopeStale("team:t1") {
		t.Fatal("dirty must be stale regardless of TTL")
	}
	src.recordIndexed("team:t1")
	if src.ScopeStale("team:t1") {
		t.Fatal("clean after recordIndexed")
	}
}

func TestFreshnessSingleFlight(t *testing.T) {
	src := NewDBSource(nil, nil, testLog())
	if !src.tryBeginRefresh("human:h1") {
		t.Fatal("first refresh must claim the slot")
	}
	if src.tryBeginRefresh("human:h1") {
		t.Fatal("second refresh must be single-flight")
	}
	src.endRefresh("human:h1", true)
	if src.ScopeStale("human:h1") {
		t.Fatal("successful refresh records freshness")
	}
	if !src.tryBeginRefresh("human:h1") {
		t.Fatal("slot must be released by endRefresh")
	}
	src.endRefresh("human:h1", false)
}

func TestRefreshScopeSyncWithoutIndexerIsNoop(t *testing.T) {
	src := NewDBSource(nil, nil, testLog())
	did, err := src.refreshScopeSync(context.Background(), "human:h1")
	if did || err != nil {
		t.Fatalf("refreshScopeSync = %v, %v; want false, nil", did, err)
	}
}

func TestRunNightlyRebuildWithoutIndexerReturns(t *testing.T) {
	src := NewDBSource(nil, nil, testLog())
	// No indexer: returns immediately, never blocks.
	src.RunNightlyRebuild(context.Background(), 3, testLog())
}

// TestDBSourceScopeStaleMarker pins the stale bit carried by Scope/Scopes:
// fresh after recordIndexed, stale after MarkScopeDirty.
func TestDBSourceScopeStaleMarker(t *testing.T) {
	db, mock := newMockDB(t)
	src := NewDBSource(db, nil, testLog())
	src.Now = func() time.Time { return testNow }
	src.recordIndexed("human:h1")

	scopeExists(mock, "human", "h1", 1)
	info, ok, err := src.Scope(context.Background(), "human:h1")
	if err != nil || !ok {
		t.Fatalf("Scope = ok=%v err=%v", ok, err)
	}
	if info.Stale {
		t.Fatal("Scope.Stale = true right after recordIndexed")
	}

	src.MarkScopeDirty("human:h1")
	scopeExists(mock, "human", "h1", 1)
	info, ok, err = src.Scope(context.Background(), "human:h1")
	if err != nil || !ok {
		t.Fatalf("Scope = ok=%v err=%v", ok, err)
	}
	if !info.Stale {
		t.Fatal("Scope.Stale = false after MarkScopeDirty")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}
