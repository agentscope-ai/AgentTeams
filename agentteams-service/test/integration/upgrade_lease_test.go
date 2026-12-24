//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
)

func TestUpgradeLease(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	if _, err := s.Ops.ExecContext(ctx, "DELETE FROM upgrade_leases WHERE scope = 'kernel:upgrade'"); err != nil {
		t.Fatal(err)
	}
	release1, err := db.AcquireUpgradeLease(ctx, s.Ops, "holder-1", time.Minute)
	if err != nil {
		t.Fatalf("acquire 1: %v", err)
	}
	if _, err := db.AcquireUpgradeLease(ctx, s.Ops, "holder-2", time.Minute); err == nil {
		t.Fatal("second holder must not acquire a live lease")
	}
	release1()
	release1() // idempotent
	release2, err := db.AcquireUpgradeLease(ctx, s.Ops, "holder-2", time.Minute)
	if err != nil {
		t.Fatalf("acquire 2 after release: %v", err)
	}
	release2()
}
