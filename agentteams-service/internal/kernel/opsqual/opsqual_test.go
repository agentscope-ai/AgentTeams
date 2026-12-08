package opsqual

import "testing"

func TestTableDefault(t *testing.T) {
	// The default qualifier must preserve the historical "ops" literal so
	// existing deployments (OPS_DSN pointing at a schema named "ops") and
	// the kernel unit tests behave unchanged.
	if got := Table("audit_events"); got != "ops.audit_events" {
		t.Fatalf("Table(audit_events) = %q, want ops.audit_events", got)
	}
	if got := Schema(); got != "ops" {
		t.Fatalf("Schema() = %q, want ops", got)
	}
}

func TestSetChangesQualifier(t *testing.T) {
	Set("ops_night1")
	defer Set("ops") // restore for other tests in the process
	if got := Table("outbox"); got != "ops_night1.outbox" {
		t.Fatalf("Table(outbox) after Set = %q, want ops_night1.outbox", got)
	}
	if got := Schema(); got != "ops_night1" {
		t.Fatalf("Schema() after Set = %q, want ops_night1", got)
	}
	Set("") // empty name must be ignored
	if got := Table("idempotency_keys"); got != "ops_night1.idempotency_keys" {
		t.Fatalf("empty Set must not change qualifier: %q", got)
	}
}
