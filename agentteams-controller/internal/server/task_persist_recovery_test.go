package server

import (
	"encoding/json"
	"testing"
	"time"
)

func TestRecoverPersistLeader(t *testing.T) {
	h, store, leader, _ := taskPlanFixtureWithStatus(t, true)
	ctx := t.Context()
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	persistCall(t, h, leader, persistInput{Mode: "follow_up"}, 200)
	const key = "teams/alpha/shared/tasks/main/meta.json"
	task, err := h.coordination.read(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	w, err := h.coordination.worker(ctx, "lead-cr")
	if err != nil {
		t.Fatal(err)
	}
	sleep := "Sleeping"
	w.Spec.State = &sleep
	if err := h.coordination.deps.Client.Update(ctx, w); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	watch := coordinationMap(task, "persist")
	check := func(want string) {
		t.Helper()
		got, err := h.coordination.worker(ctx, "lead-cr")
		if err != nil || got.Spec.DesiredState() != want {
			t.Fatalf("want %s, got %s err %v", want, got.Spec.DesiredState(), err)
		}
	}
	save := func() {
		b, _ := json.Marshal(task)
		if err := store.PutObject(ctx, key, b); err != nil {
			t.Fatal(err)
		}
	}
	recoverWatch := func() {
		body, _ := store.GetObject(ctx, key)
		h.recoverPersistLeader(ctx, key, task, body, now)
	}
	recoverWatch()
	check(sleep)
	watch["checkedAt"] = now.Add(-3 * time.Minute).Format(time.RFC3339)
	watch["nextProbe"] = now.Add(time.Minute).Format(time.RFC3339)
	save()
	recoverWatch()
	check(sleep)
	delete(watch, "nextProbe")
	for k, v := range map[string]any{"assigned_to": "worker-cr", "team_id": "other", "task_cancellation": map[string]any{}, "status": "completed", "decision_status": "closed"} {
		old := task[k]
		task[k] = v
		save()
		recoverWatch()
		check(sleep)
		task[k] = old
	}
	watch["state"] = "budget_reached"
	save()
	recoverWatch()
	check(sleep)
	watch["state"] = "tracking"
	save()
	before, _ := store.GetObject(ctx, key)
	watch["generation"] = "reconfigured"
	save()
	h.recoverPersistLeader(ctx, key, task, before, now)
	check(sleep)
	h.recoverTaskNotifications(ctx)
	check("Running")
	got, _ := h.coordination.read(ctx, key)
	if coordinationMap(got, "persist")["delivery"] != nil || coordinationMap(got, "task_notifications")["persist"] != nil {
		t.Fatal("recovery scheduled model work")
	}
}
