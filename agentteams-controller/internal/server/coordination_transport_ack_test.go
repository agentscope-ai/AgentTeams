package server

import (
	"testing"
	"time"
)

func TestMatrixAssignmentAcknowledged(t *testing.T) {
	cases := []struct {
		name string
		task map[string]any
		want bool
	}{
		{"execution claim", map[string]any{"status": "assigned", "execution": map[string]any{"process_id": "p1"}}, true},
		{"in progress", map[string]any{"status": "in_progress"}, true},
		{"submitted", map[string]any{"status": "submitted"}, true},
		{"completed", map[string]any{"status": "completed"}, true},
		{"blocked", map[string]any{"status": "blocked"}, true},
		{"assigned only", map[string]any{"status": "assigned"}, false},
		{"prepared only", map[string]any{"status": "prepared"}, false},
		{"empty execution", map[string]any{"status": "assigned", "execution": map[string]any{}}, false},
		{"nil task", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := matrixAssignmentAcknowledged(tc.task); got != tc.want {
				t.Fatalf("matrixAssignmentAcknowledged(%v) = %v, want %v", tc.task, got, tc.want)
			}
		})
	}
}

func TestRequeueUnackedMatrix(t *testing.T) {
	now := time.Date(2026, 12, 8, 21, 0, 0, 0, time.UTC)
	fresh := &coordinationDelivery{Status: "running", NativeID: "matrix:1", SentAt: now.Add(-10 * time.Second), Attempts: 1}
	if fresh.requeueUnackedMatrix(now) {
		t.Fatal("a recent unacknowledged delivery must not be requeued")
	}
	expired := &coordinationDelivery{Status: "running", NativeID: "matrix:1", MatrixEventID: "1", SentAt: now.Add(-3 * time.Minute), Attempts: 1}
	if !expired.requeueUnackedMatrix(now) {
		t.Fatal("an expired unacknowledged delivery must be requeued")
	}
	if expired.Status != "queued" || expired.NativeID != "" || expired.MatrixEventID != "" || !expired.SentAt.IsZero() || expired.Attempts != 2 {
		t.Fatalf("unexpected requeued delivery: %+v", expired)
	}
	if !expired.NextAttempt.After(now) {
		t.Fatalf("requeue must schedule a future attempt: %v", expired.NextAttempt)
	}
	if (&coordinationDelivery{Status: "completed", NativeID: "matrix:1", SentAt: now.Add(-time.Hour)}).requeueUnackedMatrix(now) {
		t.Fatal("a completed delivery must never be requeued")
	}
	exhausted := &coordinationDelivery{Status: "running", NativeID: "matrix:1", SentAt: now.Add(-time.Hour), Attempts: maxMatrixExecutionRetries}
	if !exhausted.requeueUnackedMatrix(now) {
		t.Fatal("an exhausted delivery must transition to failed")
	}
	if exhausted.Status != "failed" || exhausted.Error == "" || !exhausted.NextAttempt.IsZero() {
		t.Fatalf("unexpected exhausted delivery: %+v", exhausted)
	}
}
