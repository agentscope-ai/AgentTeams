//go:build integration

package integration

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/lease"
	klog "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/log"
)

func TestRuntimeLease(t *testing.T) {
	opsDSN := os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if opsDSN == "" {
		t.Skip("integration: OPS DSN not set")
	}
	ctx := context.Background()
	lg, err := klog.New("error", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, os.Getenv("AGENTTEAMS_TEST_RES_DSN"), opsDSN, "it-lease", lg); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ops, err := db.Open(ctx, opsDSN)
	if err != nil {
		t.Fatalf("open ops: %v", err)
	}
	defer ops.Close()
	if _, err := ops.ExecContext(ctx, "DELETE FROM runtime_leases WHERE scope = ?", lease.ScopeTaskForgeWrite); err != nil {
		t.Fatalf("clean: %v", err)
	}
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	s := &lease.Store{DB: ops, Now: func() time.Time { return now }}
	ok, err := s.Acquire(ctx, lease.ScopeTaskForgeWrite, "a", 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("acquire a = %v %v", ok, err)
	}
	if ok, err = s.Acquire(ctx, lease.ScopeTaskForgeWrite, "b", 10*time.Second); err != nil || ok {
		t.Fatalf("b must not acquire: %v %v", ok, err)
	}
	now = now.Add(5 * time.Second)
	if ok, err = s.Acquire(ctx, lease.ScopeTaskForgeWrite, "a", 10*time.Second); err != nil || !ok {
		t.Fatalf("renew a = %v %v", ok, err)
	}
	holder, until, held, err := s.Holder(ctx, lease.ScopeTaskForgeWrite)
	if err != nil || !held || holder != "a" || !until.After(now) {
		t.Fatalf("holder = %q %v %v %v", holder, until, held, err)
	}
	now = now.Add(11 * time.Second) // past the renewed lease (t0+5+10 == t0+15)
	if ok, err = s.Acquire(ctx, lease.ScopeTaskForgeWrite, "b", 10*time.Second); err != nil || !ok {
		t.Fatalf("b takeover = %v %v", ok, err)
	}
	if err := s.Release(ctx, lease.ScopeTaskForgeWrite, "b"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, _, held, _ := s.Holder(ctx, lease.ScopeTaskForgeWrite); held {
		t.Fatalf("lease still held after release")
	}
}
