package server

import (
	"encoding/json"
	"testing"
	"time"
)

func TestOrdinaryLeaderFollowup(t *testing.T) {
	h, store, leader, _ := taskPlanFixtureWithStatus(t, true)
	ctx := t.Context()
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	const key = "teams/alpha/shared/tasks/main/meta.json"
	main, _ := h.coordination.read(ctx, key)
	n := main["tasks"].([]any)[0].(map[string]any)
	childKey := "teams/alpha/shared/tasks/" + n["task_id"].(string) + "/meta.json"
	child, _ := h.coordination.read(ctx, childKey)
	now := time.Now().UTC()
	n["status"], n["review_id"], n["submission_id"] = "blocked", "review1", "submission1"
	child["status"], child["submission_id"], child["reviewed_at"] = "blocked", "submission1", now.Format(time.RFC3339Nano)
	review := map[string]any{"id": "review1", "submissionId": "submission1", "accepted": false, "status": "blocked"}
	child["task_review"] = review
	save := func(k string, obj any) []byte {
		data, _ := json.Marshal(obj)
		if err := store.PutObject(ctx, k, data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	save(childKey, child)
	body := save(key, main)
	delivery := "followup-review1"
	read := func() map[string]any { m, _ := h.coordination.read(ctx, key); return m }
	h.recoverLeaderFollowup(ctx, key, body, now)
	if currentInspection(read(), delivery) {
		t.Fatal("early wake")
	}
	later := now.Add(6 * time.Minute)
	for field, value := range map[string]any{
		"decision_class": "r1", "decision_status": "pending", "task_deleting": true,
		"attention": []any{map[string]any{"resolved": false}},
		"room_id":   "!elsewhere:test", "team_id": "another", "submission_id": "different", "status": "completed",
	} {
		old, existed := child[field]
		child[field] = value
		if leaderFollowupDue(main, n, child, later) {
			t.Fatalf("unsafe follow-up for %s", field)
		}
		if existed {
			child[field] = old
		} else {
			delete(child, field)
		}
	}
	for _, field := range []string{"resumeInput", "replacementSpec", "replacementNodes"} {
		review[field] = "pending"
		if leaderFollowupDue(main, n, child, later) {
			t.Fatal(field)
		}
		delete(review, field)
	}
	for field, v := range map[string]any{"persist": map[string]any{"mode": "follow_up"}, "decision_status": "pending", "task_cancellation": true, "status": "completed"} {
		old := main[field]
		main[field] = v
		if ordinaryFollowup(main) {
			t.Fatal(field)
		}
		main[field] = old
	}
	if !leaderFollowupDue(main, n, child, later) || !ordinaryFollowup(main) {
		t.Fatalf("invalid fixture %v %v %v", main["status"], child["task_plan_id"], coordinationMap(main, "task_plan")["id"])
	}
	h.recoverLeaderFollowup(ctx, key, body, later)
	got := read()
	notice := coordinationMap(coordinationMap(got, "task_notifications"), delivery)
	if !currentInspection(got, delivery) || notice["status"] != "queued" || got["persist"] != nil {
		t.Fatalf("followup not queued: %v owner=%v", notice, main["assigned_to"])
	}
	before, _ := store.GetObject(ctx, key)
	h.recoverLeaderFollowup(ctx, key, body, later)
	h.recoverLeaderFollowup(ctx, key, before, later.Add(time.Hour))
	after, _ := store.GetObject(ctx, key)
	if string(before) != string(after) {
		t.Fatal("duplicate wake")
	}
	original := notice["event_id"].(string)
	raw, _ := store.GetObject(ctx, coordinationPending+original+".json")
	var out coordinationDelivery
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	resolved, err := h.coordination.resolve(ctx, out.Event, leader)
	if err != nil {
		t.Fatalf("queued event no longer resolves: %v", err)
	}
	if out.notificationEventType(resolved) != "org.agentteams.coordination" {
		t.Fatal("private check leaked into room chat")
	}
	out.Status = "ignored"
	out.NativeID = "matrix:$already"
	save(coordinationDone+original+".json", out)
	if h.undeliveredFollowup(ctx, got, delivery) != nil {
		t.Fatal("ambiguous delivery replayed")
	}
	out.NativeID = ""
	save(coordinationDone+original+".json", out)
	h.recoverLeaderFollowup(ctx, key, before, later.Add(time.Hour))
	got = read()
	retry := coordinationMap(coordinationMap(got, "task_notifications"), delivery)
	if retry["status"] != "queued" || retry["event_id"] == original || retry["retry_of"] != original {
		t.Fatalf("missing fenced recovery: %v", retry)
	}
	if h.undeliveredFollowup(ctx, got, delivery) != nil {
		t.Fatal("unbounded retries")
	}
	got["tasks"].([]any)[0].(map[string]any)["status"] = "completed"
	if currentInspection(got, delivery) {
		t.Fatal("stale wake")
	}
}
