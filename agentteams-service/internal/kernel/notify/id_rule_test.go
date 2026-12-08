package notify

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestSignalEventIDDeterministic(t *testing.T) {
	in := SignalEventInput{TeamID: "team1", ProjectID: "proj1", TaskID: "task1", EventType: "SIG-COMPLETE", SourceEvent: "submit", Iteration: "", Fingerprint: "fp1", Attempt: "1", AuditSeq: "0"}
	id := SignalEventID(in)
	if !strings.HasPrefix(id, "ev_") || len(id) != 19 {
		t.Fatalf("id = %q, want ev_ + 16 hex", id)
	}
	if _, err := hex.DecodeString(id[3:]); err != nil {
		t.Fatalf("id not hex: %v", err)
	}
	if again := SignalEventID(in); again != id {
		t.Fatalf("not deterministic: %q vs %q", id, again)
	}
	different := []SignalEventInput{in, in, in, in, in, in, in, in, in}
	different[1].TeamID = "team2"
	different[2].ProjectID = "proj2"
	different[3].TaskID = "task2"
	different[4].Iteration = "2"
	different[5].Fingerprint = "fp2"
	different[6].Attempt = "2"
	different[7].AuditSeq = "1"
	different[8].SourceEvent = "accept"
	for i, v := range different[1:] {
		if SignalEventID(v) == id {
			t.Fatalf("field %d did not change the id", i+1)
		}
	}
	reject := in
	reject.EventType, reject.Discriminator = "SIG-MISMATCH", "reject|submitted|revision"
	if SignalEventID(reject) == SignalEventID(in) {
		t.Fatal("discriminator did not change the id")
	}
}

func TestOutboxEventIDUsesOperationIdentity(t *testing.T) {
	sig := Signal{Type: "SIG-ATTENTION", SourceEvent: "attention.raised"}
	payload := []byte(`{"task_id":"t1","iteration":2,"attempt":1,"audit_seq":3,"status":"blocked"}`)
	a := outboxEventID(sig, "team1", "proj1", "t1", payload)
	if b := outboxEventID(sig, "team1", "proj1", "t1", payload); a != b {
		t.Fatalf("not deterministic: %q vs %q", a, b)
	}
	payload2 := []byte(`{"task_id":"t1","iteration":2,"attempt":1,"audit_seq":4,"status":"blocked"}`)
	if b := outboxEventID(sig, "team1", "proj1", "t1", payload2); a == b {
		t.Fatal("audit_seq change did not change the id")
	}
	mismatch := Signal{Type: "SIG-MISMATCH", SourceEvent: "task.reject"}
	rp := []byte(`{"action":"reject","from":"submitted","to":"revision"}`)
	rp2 := []byte(`{"action":"reject","from":"in_progress","to":"revision"}`)
	if outboxEventID(mismatch, "", "p", "t", rp) == outboxEventID(mismatch, "", "p", "t", rp2) {
		t.Fatal("rejection discriminator did not change the id")
	}
}
