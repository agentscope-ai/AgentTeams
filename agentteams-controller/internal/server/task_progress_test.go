package server

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestProgressGroupsAndQuietProbe(t *testing.T) {
	a := map[string]any{"status": "completed", "step_id": "a"}
	b := map[string]any{"status": "in_progress", "step_id": "b"}
	task := map[string]any{"tasks": []any{a, b, map[string]any{"step_id": "new", "status": "planned"}}, "task_progress_groups": []taskProgressGroup{{Title: "Build", Steps: []string{"a", "b"}}}}
	groups := progressGroups(task)
	if len(groups) != 2 || groups[0].Status != "in_progress" || groups[1].Steps[0] != "new" {
		t.Fatal(groups)
	}
	if !quietProgress(task, nil) || quietProgress(task, map[string]any{"stalled": true}) {
		t.Fatal("incorrect probe")
	}
	for _, s := range []string{"blocked", "assigned", "submitted", "completed"} {
		b["status"] = s
		if quietProgress(task, nil) {
			t.Fatal(s)
		}
	}
	w := map[string]any{"details": map[string]any{"done": 2, "total": 3}}
	d := coordinationMap(progressWatch(w, progressGroups(task)), "details")
	if d["groupDone"] != 1 || d["groupTotal"] != 2 || coordinationMap(w, "details")["groupDone"] != nil {
		t.Fatal(d)
	}
	task["task_progress_groups"] = []taskProgressGroup{{Title: "bad", Steps: []string{"a", "a"}}}
	if progressGroups(task) != nil {
		t.Fatal("duplicate group membership")
	}
}

func TestReworkRepeatedRoundsKeepPlanSize(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	key := "teams/alpha/shared/tasks/main/meta.json"
	main, _ := h.coordination.read(t.Context(), key)
	id := taskPlanExecutionID("alpha", "main", "A")
	for i := 0; i < 4; i++ {
		var start map[string]any
		for _, v := range main["tasks"].([]any) {
			n := v.(map[string]any)
			if n["task_id"] == id {
				start = n
			}
		}
		if start == nil {
			t.Fatal(id)
		}
		start["status"] = "completed"
		start["submission_id"] = "accepted"
		putTask(store, strings.Replace(key, "/main/", "/"+id+"/", 1), map[string]any{"task_id": id, "task_plan_id": coordinationMap(main, "task_plan")["id"], "main_task_id": "main", "assigned_to": start["assigned_to"], "spec": start["spec"]})
		rid := fmt.Sprint(i)
		if err := h.reworkTaskPlan(t.Context(), key, main, id, rid, taskReworkRequest{SubmissionID: "accepted", Spec: "fix " + rid, Note: "evidence"}); err != nil {
			t.Fatal(err)
		}
		id = reworkExecutionID(rid, id)
		if len(main["tasks"].([]any)) != 3 {
			t.Fatal("plan grew")
		}
		for _, v := range main["tasks"].([]any) {
			n := v.(map[string]any)
			if n["task_id"] == id && (strings.Count(coordinationString(n, "spec"), "# Rework requirements") != 1 || !strings.Contains(coordinationString(n, "spec"), "fix "+rid)) {
				t.Fatal(n)
			}
		}
	}
}

func TestPersistProgressRequiresEveryRunningCheckpoint(t *testing.T) {
	h, store, _, _ := taskPlanFixture(t)
	now := time.Now().UTC()
	last := now.Add(-time.Minute)
	key := "teams/alpha/shared/tasks/main/meta.json"
	task := map[string]any{"task_id": "main", "tasks": []any{map[string]any{"task_id": "first", "status": "in_progress"}, map[string]any{"task_id": "second", "status": "in_progress"}}}
	probe := func() bool {
		return h.progressSinceProbe(t.Context(), key, task, map[string]any{"lastWake": last.Format(time.RFC3339Nano)}, map[string]any{"stalled": true}, now)
	}
	save := func(id string, at time.Time) {
		putTask(store, strings.Replace(key, "/main/", "/"+id+"/", 1), map[string]any{"task_id": id, "main_task_id": "main", "status": "in_progress", "execution": map[string]any{"state": "active", "checkpoint": map[string]any{"saved_at": at.Format(time.RFC3339Nano)}}})
	}
	save("first", now)
	save("second", last)
	if probe() {
		t.Fatal("silent sibling needs review")
	}
	save("second", now)
	if !probe() {
		t.Fatal("fresh checkpoints should not wake the model")
	}
}

func TestFreshDispatchIsProgressUntilAcknowledgedOrStalled(t *testing.T) {
	h, store, _, _ := taskPlanFixture(t)
	now := time.Now().UTC()
	last := now.Add(-time.Minute)
	key := "teams/alpha/shared/tasks/main/meta.json"
	task := map[string]any{"task_id": "main", "tasks": []any{map[string]any{"task_id": "qa", "status": "assigned"}}}
	probe := func(state string, sent time.Time, stalled bool) bool {
		putTask(store, strings.Replace(key, "/main/", "/qa/", 1), map[string]any{"main_task_id": "main", "task_id": "qa", "status": "assigned", "task_notifications": map[string]any{"assigned": map[string]any{"status": state, "updated_at": sent.Format(time.RFC3339Nano)}}})
		return h.progressSinceProbe(t.Context(), key, task, map[string]any{"lastWake": last.Format(time.RFC3339Nano)}, map[string]any{"stalled": stalled}, now)
	}
	if !probe("queued", now, false) || probe("queued", last, false) || probe("pending", now, false) || probe("queued", now, true) || probe("queued", now.Add(time.Minute), false) {
		t.Fatal("expected only a new successful assignment to count")
	}
	task["tasks"] = append(task["tasks"].([]any), map[string]any{"status": "blocked"})
	if probe("queued", now, false) {
		t.Fatal("blocked sibling needs review")
	}
}
