package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLeaderInputResumeWithoutPersist(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	ctx := t.Context()
	const root = "teams/alpha/shared/tasks/"
	mainID := sourceMainTaskID("manager", "alpha", "lead", "$start")
	mainKey := root + mainID + "/meta.json"
	main, _ := h.coordination.read(ctx, root+"main/meta.json")
	main["task_id"] = mainID
	main["task_origin"] = map[string]any{"dispatch_agent": "manager", "event_id": "$start"}
	putTask(store, mainKey, main)
	plan := planRequest()
	plan.Nodes = plan.Nodes[:1]
	data, _ := json.Marshal(plan)
	r := httptest.NewRequest("POST", "/plan", strings.NewReader(string(data)))
	r.SetPathValue("id", mainID)
	w := httptest.NewRecorder()
	h.PlanTask(w, withCaller(r, leader))
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	id := taskPlanExecutionID("alpha", mainID, "A")
	sub := submitPlannedCandidate(t, h, store, id, "worker-cr", "Waiting for the exact main attachment", "BLOCKED")
	review := func(name string) *httptest.ResponseRecorder {
		data, _ := json.Marshal(taskReviewRequest{SubmissionID: sub, Note: "Missing input", ResumeInput: name})
		r := httptest.NewRequest("POST", "/reject", strings.NewReader(string(data)))
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		h.ReviewTask(false)(w, withCaller(r, leader))
		return w
	}
	if w := review("../x"); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := review("input.txt"); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	prefix := "shared/tasks/" + mainID + "/input/"
	store.PutObject(ctx, prefix+"other.txt", []byte("other"))
	scan := func() map[string]any {
		h.recoverTaskNotifications(ctx)
		m, err := h.coordination.read(ctx, mainKey)
		if err != nil || m["persist"] != nil {
			t.Fatal(err)
		}
		return m["tasks"].([]any)[0].(map[string]any)
	}
	if n := scan(); n["status"] != "blocked" {
		t.Fatal(n)
	}
	store.PutObject(ctx, prefix+"input.txt", []byte("correct"))
	main, _ = h.coordination.read(ctx, mainKey)
	main["attention"] = []any{map[string]any{"kind": "approval", "resolved": false}}
	putTask(store, mainKey, main)
	if n := scan(); n["status"] != "blocked" {
		t.Fatal(n)
	}
	delete(main, "attention")
	putTask(store, mainKey, main)
	n := scan()
	if n["revision_of"] != id || n["status"] != "assigned" {
		t.Fatalf("not dispatched: %+v", n)
	}
	if n2 := scan(); n2["task_id"] != n["task_id"] {
		t.Fatal("duplicate dispatch")
	}
	if w := review("input.txt"); w.Code != 200 {
		t.Fatal("lost response retry", w.Code, w.Body.String())
	}
	key := root + coordinationString(n, "task_id") + "/meta.json"
	child, err := h.coordination.read(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.taskBeginInputs(r, key, child, nil); err != nil {
		t.Fatal(err)
	}
	store.PutObject(ctx, prefix+"input.txt", []byte("changed"))
	if _, _, err := h.taskBeginInputs(r, key, child, nil); err == nil {
		t.Fatal("allowed swapped input")
	}
	store.PutObject(ctx, prefix+"input.txt", []byte("correct"))
	submitPlannedCandidate(t, h, store, coordinationString(n, "task_id"), "worker-cr", "Reviewed original attachment")
	final, err := h.coordination.read(ctx, mainKey)
	if err != nil || !coordinationReady(final) || coordinationMap(coordinationMap(final, "task_attempts"), id)["status"] != "blocked" {
		t.Fatal("old blocker prevented closure or lost its evidence", err)
	}
}
