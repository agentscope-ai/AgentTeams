//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// TestUpgradeLeaseFreezesBackgroundWorkers is the A3 acceptance shape: while a
// module activation holds kernel:upgrade, the scheduler/scanner/notify loops
// must observe Paused=true and return without doing work; releasing the lease
// restores normal operation.
func TestUpgradeLeaseFreezesBackgroundWorkers(t *testing.T) {
	ctx := context.Background()
	store, _ := newTaskStore(t)
	if store.Ops == nil {
		t.Skip("integration: ops DSN not set")
	}
	// Start clean.
	if _, err := store.Ops.ExecContext(ctx, "DELETE FROM upgrade_leases"); err != nil {
		t.Fatal(err)
	}
	probe := func(pctx context.Context) bool {
		held, err := db.UpgradeLeaseHeld(pctx, store.Ops)
		if err != nil {
			t.Fatalf("lease probe: %v", err)
		}
		return held
	}
	if probe(ctx) {
		t.Fatal("upgrade lease unexpectedly held before acquire")
	}
	release, err := db.AcquireUpgradeLease(ctx, store.Ops, "it-freeze", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !probe(ctx) {
		t.Fatal("upgrade lease not visible after acquire")
	}
	scanner := task.NewScanner(store, nil)
	scanner.Paused = probe
	if stats, err := scanner.ScanOnce(ctx); err != nil || stats.Unblocked != 0 || stats.Wakes != 0 {
		t.Fatalf("frozen scan did work: %#v err=%v", stats, err)
	}
	sched := task.NewScheduler(store, nil)
	sched.Paused = probe
	if stats, err := sched.Tick(ctx); err != nil || stats.Loops != 0 || stats.Created != 0 {
		t.Fatalf("frozen tick did work: %#v err=%v", stats, err)
	}
	release()
	if probe(ctx) {
		t.Fatal("upgrade lease still held after release")
	}
}
