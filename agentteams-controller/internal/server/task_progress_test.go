package server

import (
	"fmt"
	"strings"
	"testing"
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
