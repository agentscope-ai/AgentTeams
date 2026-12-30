package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestTaskPlanLeavesViewsToClient(t *testing.T) {
	h, store, caller, _ := taskPlanFixture(t)
	got := callPlan(h, caller, planRequest())
	saved, err := store.GetObject(context.Background(), "teams/alpha/shared/tasks/main/meta.json")
	if got.Code != 200 || err != nil || bytes.Contains(saved, []byte(`"workbenches"`)) || bytes.Contains(got.Body.Bytes(), []byte(`"workbenches"`)) {
		t.Fatal(err, got.Body.String(), string(saved))
	}
}

func TestTaskPlanWorkbenchSelection(t *testing.T) {
	h, store, caller, _ := taskPlanFixture(t)
	plan := func(labels []string) *httptest.ResponseRecorder {
		input := planRequest()
		data, _ := json.Marshal(map[string]any{"nodes": input.Nodes, "workbenches": labels})
		req := httptest.NewRequest("POST", "/api/v1/tasks/main/plan", bytes.NewReader(data))
		req.SetPathValue("id", "main")
		w := httptest.NewRecorder()
		h.PlanTask(w, withCaller(req, caller))
		return w
	}
	if got := plan([]string{"unregistered"}); got.Code != 400 {
		t.Fatal(got.Code)
	}
	first := plan([]string{"video", "music", "ppt", "ppt", "development"})
	if first.Code != 200 || !bytes.Contains(first.Body.Bytes(), []byte(`"workbenches":["development","music","ppt","video"]`)) {
		t.Fatal(first.Body.String())
	}
	again := callPlan(h, caller, planRequest())
	if again.Code != 200 {
		t.Fatal(again.Body.String())
	}
	saved, err := store.GetObject(context.Background(), "teams/alpha/shared/tasks/main/meta.json")
	if err != nil || !bytes.Contains(saved, []byte(`"workbenches":["development","music","ppt","video"]`)) {
		t.Fatal(err, string(saved))
	}
	if validateTaskPlanCommit(httptest.NewRecorder(), saved, bytes.Replace(saved, []byte(`["development","music","ppt","video"]`), []byte(`[]`), 1)) {
		t.Fatal("direct edit accepted")
	}
	h, _, caller, _ = taskPlanFixture(t)
	if got := plan([]string{}); got.Code != 200 || !bytes.Contains(got.Body.Bytes(), []byte(`"workbenches":[]`)) {
		t.Fatal(got.Body.String())
	}
}
