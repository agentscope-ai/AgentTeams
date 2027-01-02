package server

import (
	"encoding/json"
	"testing"
	"time"
)

func TestReviewReconciliation(t *testing.T) {
	for _, status := range []string{"failed", "completed", "ignored"} {
		t.Run(status, func(t *testing.T) {
			h, store, leader, _ := taskPlanFixtureWithStatus(t, true)
			ctx := t.Context()
			if w := callPlan(h, leader, planRequest()); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			const key = "teams/alpha/shared/tasks/main/meta.json"
			main, _ := h.coordination.read(ctx, key)
			nodes := main["tasks"].([]any)
			n := nodes[0].(map[string]any)
			id := n["task_id"].(string)
			ck := "teams/alpha/shared/tasks/" + id + "/meta.json"
			child, _ := h.coordination.read(ctx, ck)
			now := time.Now().UTC()
			const receipt = "12345678901234567890123456789012"
			n["status"], n["decision_class"] = "in_progress", "r1"
			main["status"] = "in_progress"
			child["status"], child["decision_class"], child["result_status"], child["submission_id"] = "submitted", "r1", "SUCCESS", "candidate"
			child["submitted_at"] = now.Add(-time.Hour).Format(time.RFC3339Nano)
			decision := map[string]any{"kind": "approval", "submissionId": "candidate", "resolved": false}
			child["attention"] = []any{decision}
			child["task_notifications"] = map[string]any{"submitted": map[string]any{"event_id": receipt, "status": "queued"}}
			d := coordinationDelivery{Created: now.Add(-time.Hour), Status: status, Event: coordinationEvent{ID: receipt, Kind: "task_submitted", Protocol: "task/v1", MainTaskID: "main", TaskID: id, SubmissionID: "candidate", RoomID: main["room_id"].(string)}}
			save := func(k string, o any) []byte {
				b, _ := json.Marshal(o)
				if err := store.PutObject(ctx, k, b); err != nil {
					t.Fatal(err)
				}
				return b
			}
			before := save(key, main)
			check := func() { h.inspectUnsettledReview(ctx, ck, save(ck, child), now) }
			check()
			save(coordinationDone+receipt+".json", d)
			check()
			decision["resolved"], decision["decision"] = true, "rejected"
			child["submission_id"] = "other"
			check()
			after, _ := store.GetObject(ctx, key)
			if string(after) != string(before) {
				t.Fatal("stale or pending review was woken")
			}
			child["submission_id"] = "candidate"
			check()
			got, _ := h.coordination.read(ctx, key)
			delivery := reviewFollowupID(main, id, "candidate", receipt)
			if delivery == "" || !currentInspection(got, delivery) {
				t.Fatalf("no recovery for %s: %v", id, got["task_notifications"])
			}
			before, _ = store.GetObject(ctx, key)
			h.inspectUnsettledReview(ctx, ck, save(ck, child), now.Add(time.Hour))
			after, _ = store.GetObject(ctx, key)
			if string(before) != string(after) {
				t.Fatal("duplicate wake")
			}
			got["tasks"].([]any)[1].(map[string]any)["status"] = "completed"
			if currentInspection(got, delivery) {
				t.Fatal("stale result snapshot")
			}
			got["status"] = "completed"
			if currentInspection(got, delivery) {
				t.Fatal("closed main")
			}
		})
	}
}
