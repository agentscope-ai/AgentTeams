//go:build integration

package integration

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	klog "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/log"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
)

func TestModuleVersionsRecorder(t *testing.T) {
	resDSN, opsDSN := os.Getenv("AGENTTEAMS_TEST_RES_DSN"), os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if resDSN == "" || opsDSN == "" {
		t.Skip("integration: DSNs not set")
	}
	ctx := context.Background()
	lg, err := klog.New("error", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, resDSN, opsDSN, "it-modver", lg); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ops, err := db.Open(ctx, opsDSN)
	if err != nil {
		t.Fatalf("open ops: %v", err)
	}
	defer ops.Close()
	if _, err := ops.ExecContext(ctx, "DELETE FROM module_versions"); err != nil {
		t.Fatalf("clean: %v", err)
	}
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	rec := &module.SQLRecorder{DB: ops, Now: func() time.Time { return now }}
	if err := rec.Record(ctx, "powercontext", "1.0.0", "staged", "", "sha1", "mh1"); err != nil {
		t.Fatalf("staged: %v", err)
	}
	if err := rec.Record(ctx, "powercontext", "1.0.0", "active", "", "", ""); err != nil {
		t.Fatalf("active: %v", err)
	}
	var status string
	var activated []byte
	if err := ops.QueryRowContext(ctx, "SELECT status, activated_at FROM module_versions WHERE module_id = ? AND version = ?", "powercontext", "1.0.0").Scan(&status, &activated); err != nil {
		t.Fatalf("query: %v", err)
	}
	if status != "active" || len(activated) == 0 {
		t.Fatalf("status=%q activated=%v", status, activated)
	}
	if err := rec.Record(ctx, "powercontext", "1.0.0", "rolled_back", "0.9.0", "", ""); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if err := ops.QueryRowContext(ctx, "SELECT status FROM module_versions WHERE module_id = ? AND version = ?", "powercontext", "1.0.0").Scan(&status); err != nil {
		t.Fatalf("query2: %v", err)
	}
	if status != "rolled_back" {
		t.Fatalf("status = %q", status)
	}
}
