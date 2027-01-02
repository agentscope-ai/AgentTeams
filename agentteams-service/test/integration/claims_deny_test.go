//go:build integration

package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestClaimsDenyAudit(t *testing.T) {
	if os.Getenv("AGENTTEAMS_TEST_RES_DSN") == "" || os.Getenv("AGENTTEAMS_TEST_OPS_DSN") == "" {
		t.Skip("integration: DSNs not set")
	}
	newTaskStore(t) // ensures schemas/tables exist
	ctx := context.Background()
	ops, err := db.Open(ctx, os.Getenv("AGENTTEAMS_TEST_OPS_DSN"))
	if err != nil {
		t.Fatalf("open ops: %v", err)
	}
	defer ops.Close()
	if _, err := ops.ExecContext(ctx, "DELETE FROM ops.audit_events WHERE action = 'auth.claims'"); err != nil {
		t.Fatalf("clean: %v", err)
	}
	v := &task.ClaimsVerifier{Audience: "agentteams-service", Secret: "s", Now: time.Now}
	v.Deny = func(ctx context.Context, r *http.Request, verifyErr error) {
		tx, err := ops.BeginTx(ctx, nil)
		if err != nil {
			return
		}
		defer func() { _ = tx.Rollback() }()
		_ = audit.Record(ctx, tx, audit.Event{
			RequestID: r.Header.Get("X-Request-Id"), ActorType: r.Header.Get("X-Atf-Actor-Type"),
			ActorID: r.Header.Get("X-Atf-Actor"), Action: "auth.claims", Decision: "deny",
			DenyReason: verifyErr.Error(), Client: "it",
		}, time.Now().UTC())
		_ = tx.Commit()
	}
	ts := httptest.NewServer(v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })))
	defer ts.Close()
	req, _ := http.NewRequest(http.MethodGet, ts.URL, nil)
	req.Header.Set("X-Atf-Actor", "w1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var n int
	if err := ops.QueryRowContext(ctx, "SELECT COUNT(*) FROM ops.audit_events WHERE action = 'auth.claims' AND decision = 'deny'").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("deny rows = %d", n)
	}
}
