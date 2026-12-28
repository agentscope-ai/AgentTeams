package main

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/opsqual"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

// recordVerificationAudit writes one resource.reconcile audit row when the
// verification found blocking differences. The report digest is used as the
// idempotency key prefix so a repeated run over the same findings does not
// append duplicate rows.
func recordVerificationAudit(ctx context.Context, opsDSN string, report *resources.VerifyReport) error {
	schema, err := db.SchemaOf(opsDSN)
	if err != nil {
		return err
	}
	opsqual.Set(schema)
	pool, err := db.Open(ctx, opsDSN)
	if err != nil {
		return fmt.Errorf("open ops: %w", err)
	}
	defer pool.Close()
	return recordVerificationAuditTx(ctx, pool, report, time.Now().UTC())
}

func recordVerificationAuditTx(ctx context.Context, pool *sql.DB, report *resources.VerifyReport, now time.Time) error {
	digest, err := report.Digest()
	if err != nil {
		return fmt.Errorf("digest report: %w", err)
	}
	requestID := "agentteams-verify-" + digest[:32]
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin audit transaction: %w", err)
	}
	var existing int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+opsqual.Table("audit_events")+" WHERE request_id = ? AND action = ?",
		requestID, "resource.reconcile").Scan(&existing); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("check existing audit: %w", err)
	}
	if existing > 0 {
		_ = tx.Rollback()
		return nil
	}
	if err := audit.Record(ctx, tx, audit.Event{
		RequestID:   requestID,
		ActorType:   "system",
		ActorID:     "agentteams-verify",
		Action:      "resource.reconcile",
		Decision:    "deny",
		DenyReason:  fmt.Sprintf("%d resource difference(s); report sha256 %s", len(report.Differences), digest),
		AfterDigest: digest,
		Client:      "agentteams-verify",
	}, now); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("commit audit: %w", err)
	}
	return nil
}
