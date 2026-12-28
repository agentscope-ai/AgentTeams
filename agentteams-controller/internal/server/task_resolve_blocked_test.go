package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResolveBlockedContinuation(t *testing.T) {
	testResolveContinuation(t, "BLOCKED")
}

func TestResolveReviewedRevision(t *testing.T) {
	testResolveContinuation(t, "REVISION_NEEDED")
}

func testResolveContinuation(t *testing.T, result string) {
	t.Helper()
	h, store, leader := nativeOperationFixture(t)
	plan := planRequest()
	plan.Nodes = plan.Nodes[:1]
	if w := callPlan(h, leader, plan); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	sub := submitPlannedCandidate(t, h, store, id, "worker-cr", "Review failed", result)
	if w := rejectWithReplacement(h, leader, id, sub, ""); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	input := taskAmendRequest{Note: "continue", Spec: "Review new input", ReplacementNodes: []taskPlanNode{{ID: "review", AssignedTo: "worker-cr", Spec: "review", DependsOn: []string{}}}}
	if w := callMainAmend(h, leader, input); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	const root = "teams/alpha/shared/tasks/"
	m, _ := h.coordination.read(t.Context(), root+"main/meta.json")
	next := coordinationString(m["tasks"].([]any)[1].(map[string]any), "task_id")
	var receipt map[string]any
	resolve := func() int {
		data, _ := json.Marshal(taskAmendRequest{Note: "verified replacement", ResolvedBy: next})
		r := httptest.NewRequest("POST", "/amend", strings.NewReader(string(data)))
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		h.AmendTask(w, withCaller(r, leader))
		if w.Code == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &receipt); err != nil {
				t.Fatal(err)
			}
		}
		return w.Code
	}
	if code := resolve(); code != 409 {
		t.Fatal(code)
	}
	submitPlannedCandidate(t, h, store, next, "worker-cr", "Reviewed successfully")
	if w := callTaskComplete(h, leader, "still blocked"); w.Code != 409 {
		t.Fatal(w.Code)
	}
	m, _ = h.coordination.read(t.Context(), root+"main/meta.json")
	if result == "BLOCKED" {
		kind := "blocker-check-" + coordinationString(m, "task_correction_id")
		if coordinationMap(coordinationMap(m, "task_notifications"), kind)["status"] != "pending" {
			t.Fatal("missing blocker reminder")
		}
		sends := 0
		mx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sends++
			var content map[string]any
			if json.NewDecoder(r.Body).Decode(&content) != nil || !strings.Contains(coordinationString(content, "body"), "@lead:test") {
				t.Error("wrong target")
			}
			w.Write([]byte(`{"event_id":"$check"}`))
		}))
		defer mx.Close()
		h.coordination.deps.MatrixConfig.ServerURL = mx.URL
		for range 2 {
			if status := h.flushTaskNotification(t.Context(), root+"main/meta.json", kind); status.Status != "queued" {
				t.Fatal(status)
			}
		}
		if sends != 1 {
			t.Fatal(sends)
		}
	}
	old, _ := h.coordination.read(t.Context(), root+id+"/meta.json")
	done, _ := h.coordination.read(t.Context(), root+next+"/meta.json")
	review := coordinationMap(old, "task_review")
	if result == "REVISION_NEEDED" {
		if coordinationReady(m) || resolveBlockedAttempt(m, old, nil, "remove", "leader") {
			t.Fatal("revision must remain active without an explicit successor")
		}
		for _, tc := range []struct {
			record map[string]any
			key    string
			value  any
		}{
			{old, "result_status", "SUCCESS"},
			{review, "accepted", true},
			{review, "status", "blocked"},
			{review, "replacementSpec", "pending correction"},
			{review, "submissionId", "different"},
			{done, "task_plan_id", "other"},
			{done, "decision_class", "r1"},
			{done, "result_status", "REVISION_NEEDED"},
		} {
			value := tc.record[tc.key]
			tc.record[tc.key] = tc.value
			if resolveBlockedAttempt(m, old, done, "verified", "leader") {
				t.Fatal(tc.key)
			}
			tc.record[tc.key] = value
		}
	}
	for _, field := range []string{"decision_class", "task_plan_id", "submission_id", "main_task_id"} {
		value := old[field]
		old[field] = "r1"
		if resolveBlockedAttempt(m, old, done, "verified", "leader") {
			t.Fatal(field)
		}
		old[field] = value
	}
	args := map[string]any{"action": "amend", "taskId": id, "note": "verified replacement", "resolvedBy": next}
	w, first := callNativeOperation(h, leader, map[string]any{"mode": "begin", "arguments": args})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	for range 2 {
		if code := resolve(); code != 200 {
			t.Fatal(code)
		}
	}
	m, _ = h.coordination.read(t.Context(), root+"main/meta.json")
	if w, _ := callNativeOperation(h, leader, map[string]any{"mode": "finish", "arguments": args, "operationId": first["operationId"], "result": receipt}); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	attempt := coordinationMap(coordinationMap(m, "task_attempts"), id)
	if attempt["status"] != review["status"] || attempt["submission_id"] != sub || attempt["review_id"] != review["id"] {
		t.Fatal("lost rejected attempt")
	}
	if !coordinationReady(m) || coordinationMap(coordinationMap(m, "task_attempts"), id)["resolved_by"] != next || coordinationMap(coordinationMap(m, "task_notifications"), "ready")["status"] != "queued" {
		t.Fatal("not ready")
	}
	if w := callTaskComplete(h, leader, "reviewed"); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestLeaderCancelsOnlyObsoleteBlocker(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	plan := planRequest()
	if w := callPlan(h, leader, plan); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	sub := submitPlannedCandidate(t, h, store, id, "worker-cr", "Obsolete step", "BLOCKED")
	if w := rejectWithReplacement(h, leader, id, sub, ""); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	const root = "teams/alpha/shared/tasks/"
	remove := func() int {
		r := httptest.NewRequest("POST", "/amend", strings.NewReader(`{"remove":true,"note":"scope changed and no consumer needs this output"}`))
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		h.AmendTask(w, withCaller(r, leader))
		return w.Code
	}
	for range 2 {
		if code := remove(); code != 200 {
			t.Fatal(code)
		}
	}
	m, _ := h.coordination.read(t.Context(), root+"main/meta.json")
	if coordinationReady(m) || coordinationMap(coordinationMap(m, "task_attempts"), id)["status"] != "cancelled" {
		t.Fatal("invalid cancellation")
	}
	cid := taskPlanExecutionID("alpha", "main", "C")
	assertPlannedTaskWaiting(t, store, root+cid+"/meta.json")
	submitPlannedCandidate(t, h, store, taskPlanExecutionID("alpha", "main", "B"), "second-cr", "B")
	c, _ := h.coordination.read(t.Context(), root+cid+"/meta.json")
	if c["status"] != "assigned" || len(c["depends_on"].([]any)) != 1 {
		t.Fatal("remaining prerequisite not honored", c["status"])
	}
}
