//go:build integration

package integration

import (
	"context"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/lease"
	klog "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/log"
)

// TestRoleScopesAreIndependent pins the fix for the taskforge:write starvation:
// the scheduler, the T6 scanner and the outbox publisher each own a scope, so
// all three run in one process while replicas of the same role still exclude
// each other, and a legacy taskforge:write holder does not block any role.
func TestRoleScopesAreIndependent(t *testing.T) {
	opsDSN := os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if opsDSN == "" {
		t.Skip("integration: OPS DSN not set")
	}
	ctx := context.Background()
	lg, err := klog.New("error", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, os.Getenv("AGENTTEAMS_TEST_RES_DSN"), opsDSN, "it-lease-roles", lg); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ops, err := db.Open(ctx, opsDSN)
	if err != nil {
		t.Fatalf("open ops: %v", err)
	}
	defer ops.Close()
	roles := []string{lease.ScopeTaskForgeScheduler, lease.ScopeTaskForgeScanner, lease.ScopeTaskForgeNotify}
	all := append(append([]string{}, roles...), lease.ScopeTaskForgeWrite)
	clean := func() {
		for _, sc := range all {
			if _, err := ops.ExecContext(ctx, "DELETE FROM runtime_leases WHERE scope = ?", sc); err != nil {
				t.Fatalf("clean %s: %v", sc, err)
			}
		}
	}
	clean()
	defer clean()
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	s := &lease.Store{DB: ops, Now: func() time.Time { return now }}

	// 1) all three roles acquire with distinct holders
	for i, sc := range roles {
		ok, err := s.Acquire(ctx, sc, fmt.Sprintf("svc-role-%d", i), 10*time.Second)
		if err != nil || !ok {
			t.Fatalf("role scope %s acquire = %v %v", sc, ok, err)
		}
	}
	// 2) a replica of one role is still excluded
	if ok, err := s.Acquire(ctx, lease.ScopeTaskForgeScheduler, "svc-replica", 10*time.Second); err != nil || ok {
		t.Fatalf("scheduler replica must not acquire: %v %v", ok, err)
	}
	// 3) renewing one role keeps the others held
	now = now.Add(5 * time.Second)
	if ok, err := s.Acquire(ctx, lease.ScopeTaskForgeScheduler, "svc-role-0", 10*time.Second); err != nil || !ok {
		t.Fatalf("renew scheduler = %v %v", ok, err)
	}
	if holder, _, held, err := s.Holder(ctx, lease.ScopeTaskForgeScanner); err != nil || !held || holder != "svc-role-1" {
		t.Fatalf("scanner holder = %q %v %v", holder, held, err)
	}
	// 4) a legacy shared-scope holder must not block the per-role scopes
	if ok, err := s.Acquire(ctx, lease.ScopeTaskForgeWrite, "legacy", 10*time.Second); err != nil || !ok {
		t.Fatalf("legacy acquire = %v %v", ok, err)
	}
	// Release the role rows first: the assertion is that the legacy scope row
	// is independent of them (a fresh holder can acquire while it is held).
	for _, sc := range roles {
		if _, err := ops.ExecContext(ctx, "DELETE FROM runtime_leases WHERE scope = ?", sc); err != nil {
			t.Fatalf("release role scope %s: %v", sc, err)
		}
	}
	for i, sc := range roles {
		if ok, err := s.Acquire(ctx, sc, fmt.Sprintf("new-role-%d", i), 10*time.Second); err != nil || !ok {
			t.Fatalf("role scope %s blocked by legacy lease: %v %v", sc, ok, err)
		}
	}
}
