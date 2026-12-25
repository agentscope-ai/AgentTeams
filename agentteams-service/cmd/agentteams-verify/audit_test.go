package main

import (
	"context"
	"fmt"
	"regexp"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/opsqual"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

func newAuditTestReport() *resources.VerifyReport {
	return &resources.VerifyReport{
		Counts:         map[string]resources.VerifyCount{},
		Loops:          resources.VerifyLoops{Status: "none", Items: []resources.VerifyLoop{}},
		ExternalAgents: resources.VerifyExternalAgents{Status: "not_covered", Items: []resources.VerifyExternalAgent{}},
		Differences:    []resources.VerifyDifference{{Resource: "teams", Kind: "missing_in_db", Name: "team-a"}},
		Warnings:       []resources.VerifyWarning{},
	}
}

func TestRecordVerificationAuditWritesDeduplicatedRow(t *testing.T) {
	opsqual.Set("ops_test")
	defer opsqual.Set("ops")
	report := newAuditTestReport()
	digest, err := report.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	requestID := "agentteams-verify-" + digest[:32]
	denyReason := fmt.Sprintf("%d resource difference(s); report sha256 %s", len(report.Differences), digest)
	now := time.Date(2026, 12, 21, 17, 0, 0, 0, time.UTC)

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM ops_test.audit_events WHERE request_id = ? AND action = ?")).
		WithArgs(requestID, "resource.reconcile").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO ops_test.audit_events")).
		WithArgs(
			requestID,
			nil,
			"system",
			"agentteams-verify",
			nil,
			nil,
			nil,
			nil,
			nil,
			"resource.reconcile",
			nil,
			"deny",
			denyReason,
			nil,
			digest,
			"service",
			nil,
			"agentteams-verify",
			now,
		).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	if err := recordVerificationAuditTx(context.Background(), db, report, now); err != nil {
		t.Fatalf("recordVerificationAuditTx: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestRecordVerificationAuditSkipsExistingRow(t *testing.T) {
	opsqual.Set("ops_test")
	defer opsqual.Set("ops")
	report := newAuditTestReport()
	digest, err := report.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	requestID := "agentteams-verify-" + digest[:32]

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM ops_test.audit_events WHERE request_id = ? AND action = ?")).
		WithArgs(requestID, "resource.reconcile").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectRollback()

	if err := recordVerificationAuditTx(context.Background(), db, report, time.Now().UTC()); err != nil {
		t.Fatalf("recordVerificationAuditTx: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}
