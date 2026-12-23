package server

import (
	"encoding/json"
	"testing"
	"time"
)

func TestVerificationBudgetSurvivesRestartAndFencesNewWork(t *testing.T) {
	_, _, caller, _ := taskSubmitFixture(t)
	now := time.Now().UTC()
	e := taskExecution{State: "needs_verification", Checkpoint: &taskCheckpoint{Operation: &taskOperation{ID: "op", State: "unknown"}}}
	for _, s := range []struct {
		sec  int
		want bool
	}{{0, true}, {5, false}, {60, true}, {120, false}, {180, true}, {240, false}, {3600, false}} {
		b, _ := json.Marshal(e)
		var loaded taskExecution
		if err := json.Unmarshal(b, &loaded); err != nil {
			t.Fatal(err)
		}
		loaded.Generation++
		if loaded.admitVerification(now.Add(time.Duration(s.sec)*time.Second), caller, "worker-cr") != s.want {
			t.Fatalf("unexpected admission at %d", s.sec)
		}
		e = loaded
	}
	if e.Verification.Attempts != 3 || !e.Verification.Deadline.Equal(now.Add(4*time.Minute)) {
		t.Fatal(e.Verification)
	}
	e.Checkpoint.Operation.ID = "new"
	if !e.admitVerification(now, caller, "worker-cr") || e.Verification.Attempts != 1 {
		t.Fatal("new operation did not receive its own budget")
	}
}

func TestVerificationReconciliation(t *testing.T) {
	for _, mode := range []string{"started", "unknown", "late receipt", "reassigned", "cancelled", "live tool"} {
		t.Run(mode, func(t *testing.T) {
			h, store, caller, _ := taskSubmitFixture(t)
			key := "teams/alpha/shared/tasks/t1/meta.json"
			read := func() ([]byte, map[string]json.RawMessage) {
				b, err := store.GetObject(t.Context(), key)
				if err != nil {
					t.Fatal(err)
				}
				var m map[string]json.RawMessage
				if err := json.Unmarshal(b, &m); err != nil {
					t.Fatal(err)
				}
				return b, m
			}
			now := time.Now().UTC()
			b, _ := read()
			var task map[string]any
			json.Unmarshal(b, &task)
			op := &taskOperation{ID: "op", State: "started", Evidence: "retained"}
			if mode == "unknown" {
				op.State = "unknown"
			}
			run := taskExecution{Generation: 2, ProcessID: "process-1", InstanceID: "instance-1", State: "needs_verification", Checkpoint: &taskCheckpoint{Version: 2, Operation: op}}
			if mode != "live tool" {
				run.admitVerification(now, caller, "worker-cr")
			}
			task["execution"] = run
			putTask(store, key, task)
			b, m := read()
			h.reconcileVerification(t.Context(), key, b, m, now.Add(time.Minute))
			if got, _ := read(); string(got) != string(b) {
				t.Fatal("premature escalation")
			}
			switch mode {
			case "late receipt":
				op.State = "verified"
				run.State = "active"
				task["execution"] = run
			case "reassigned":
				task["assigned_to"] = "replacement"
			case "cancelled":
				task["status"] = "cancelled"
			}
			if mode == "late receipt" || mode == "reassigned" || mode == "cancelled" {
				putTask(store, key, task)
			}
			// Simulate two controllers racing, including a stale scan after a receipt.
			for i := 0; i < 2; i++ {
				h.reconcileVerification(t.Context(), key, b, m, now.Add(10*time.Hour))
			}
			b, m = read()
			if mode != "started" && mode != "unknown" {
				if m["task_submission"] != nil {
					t.Fatal("overwrote current task")
				}
				return
			}
			var intents map[string]taskNotificationIntent
			json.Unmarshal(m["task_notifications"], &intents)
			if string(m["result_status"]) != `"BLOCKED"` || recoveryStatus(m) || intents["submitted"].EventID == "" || intents["submitted"].Recipient != "lead-cr" {
				t.Fatalf("not handed off: %s", b)
			}
			var saved taskExecution
			json.Unmarshal(m["execution"], &saved)
			if *saved.Checkpoint.Operation != *op {
				t.Fatal("evidence changed")
			}
		})
	}
}
