package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

func TestLeaderRecoversExhaustedReviewWithoutAcceptingOrRepeatingWork(t *testing.T) {
	h, store, leader := nativeOperationFixture(t)
	plan := planRequest()
	plan.Overview = "Analyse and validate"
	plan.Nodes = plan.Nodes[:2]
	plan.Nodes[0].RequireHumanApproval = true
	plan.Nodes[1].DependsOn = []string{"A"}
	if w := callPlan(h, leader, plan); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	key := "teams/alpha/shared/tasks/" + id + "/meta.json"
	sub := submitPlannedCandidate(t, h, store, id, "worker-cr", "preview")
	read := func() map[string]any {
		child, err := h.coordination.read(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		return child
	}
	check := func() taskResource {
		r := httptest.NewRequest("GET", "/task", nil)
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		h.GetTaskResource(w, withCaller(r, leader))
		var response struct {
			Task taskResource `json:"task"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil {
			t.Fatal(w.Body.String())
		}
		return response.Task
	}
	resource := check()
	original := resource.Notifications["submitted"].EventID
	if resource.HumanApproval != "pending" || original == "" || len(read()["attention"].([]any)) != 1 {
		t.Fatalf("missing approval or review notice: %+v", resource.Notifications)
	}
	legacy := read()
	legacy["attention"] = append(legacy["attention"].([]any), map[string]any{
		"kind": "approval", "resolved": true, "resolvedActor": "human:alice", "resolvedRole": "human", "resolvedVia": "dashboard",
	})
	if humanReviewState(legacy) != "pending" {
		t.Fatal("unrelated approval bypassed the current submission")
	}
	args := map[string]any{"action": "accept", "taskId": id, "submissionId": sub, "note": "checked preview"}
	begin := map[string]any{"mode": "begin", "arguments": args}
	w, res := callNativeOperation(h, leader, begin)
	if w.Code != 409 || res["effect"] != "none" || res["humanApproval"] != "pending" {
		t.Fatalf("premature accept: %s", w.Body.String())
	}
	ledgerKey := canonicalNativeLedgerKey([]string{"default", "worker", leader.Username, "task", "alpha", id})
	if _, err := store.GetObject(t.Context(), ledgerKey); err == nil {
		t.Fatal("created ledger on known no-effect rejection")
	}
	// Recreate an older release's uncertain acceptance and missing approval request.
	child := read()
	delete(child, "attention")
	putTask(store, key, child)
	previous := canonicalNativeOperation{TaskKey: key, TaskID: id, Team: "alpha", Generation: 1, Action: "accept", ID: "prior", Intent: "previous", State: "unknown", SubmissionID: sub}
	data, _ := json.Marshal(previous)
	if err := store.PutObject(t.Context(), ledgerKey, data); err != nil {
		t.Fatal(err)
	}
	admit := map[string]any{"mode": "admit", "arguments": map[string]any{"action": "get", "taskId": id}}
	if w, res := callNativeOperation(h, leader, admit); w.Code != 200 || res["mode"] != "admitted" {
		t.Fatal(w.Body.String())
	}
	call := func(caller *authpkg.CallerIdentity, approval bool, submission, event string, want int) string {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"submissionId": submission, "eventId": event})
		req := httptest.NewRequest("POST", "/", strings.NewReader(string(raw)))
		req.SetPathValue("id", id)
		w := httptest.NewRecorder()
		mode := "recover-review"
		if approval {
			mode = "approve"
		}
		h.ReviewIntervention(mode)(w, withCaller(req, caller))
		if w.Code != want {
			t.Fatalf("want %d got %d %s", want, w.Code, w.Body.String())
		}
		if want != 202 {
			return ""
		}
		var result struct {
			Notification taskNotificationStatus `json:"notification"`
		}
		if json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Notification.Status != "queued" || result.Notification.EventID == "" {
			t.Fatalf("missing delivery %s", w.Body.String())
		}
		return result.Notification.EventID
	}
	call(leader, false, sub, original, 409)
	data, err := store.GetObject(t.Context(), coordinationPending+original+".json")
	var d coordinationDelivery
	if err != nil || json.Unmarshal(data, &d) != nil {
		t.Fatal("missing original delivery", err)
	}
	d.Status, d.Replays = "failed", maxMatrixExecutionRetries
	data, _ = json.Marshal(d)
	if err = store.PutObject(t.Context(), coordinationDone+original+".json", data); err != nil {
		t.Fatal(err)
	}
	if err = store.DeleteObject(t.Context(), coordinationPending+original+".json"); err != nil {
		t.Fatal(err)
	}
	if check().Notifications["submitted"].Status != "failed" {
		t.Fatal("Leader cannot identify failed delivery")
	}
	foreign := *leader
	foreign.Username = "worker-cr"
	call(&foreign, false, sub, original, 403)
	call(leader, false, "wrong", original, 409)
	call(leader, false, sub, "old", 409)
	call(leader, true, sub, "", 403)
	assertCurrent := func(previous coordinationEvent, current string) coordinationEvent {
		t.Helper()
		data, err := store.GetObject(t.Context(), coordinationPending+current+".json")
		var next coordinationDelivery
		if err != nil || json.Unmarshal(data, &next) != nil {
			t.Fatal("missing new delivery", err)
		}
		if active, err := h.coordination.coordinationPhasePending(t.Context(), previous); err != nil || active {
			t.Fatal("old delivery still active", err)
		}
		if active, err := h.coordination.coordinationPhasePending(t.Context(), next.Event); err != nil || !active {
			t.Fatal("new delivery not actionable", err)
		}
		return next.Event
	}
	recovered := call(leader, false, sub, original, 202)
	review := assertCurrent(d.Event, recovered)
	if recovered == original || call(leader, false, sub, original, 202) != recovered {
		t.Fatal("recovery did not deduplicate")
	}
	if len(read()["attention"].([]any)) != 1 || check().HumanApproval != "pending" {
		t.Fatal("approval not restored")
	}
	if _, err := store.GetObject(t.Context(), coordinationDone+original+".json"); err != nil {
		t.Fatal("lost archived delivery")
	}
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "alice"}
	call(admin, true, "wrong", "", 409)
	call(&authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "worker-cr"}, true, sub, "", 403)
	approved := call(admin, true, sub, "", 202)
	assertCurrent(review, approved)
	if approved == recovered || call(admin, true, sub, "", 202) != approved {
		t.Fatal("expected one new review after approval")
	}
	call(leader, false, sub, original, 409)
	if c := check(); c.HumanApproval != "approved" || c.SubmissionID != sub || c.Status != "submitted" || c.Review != nil {
		t.Fatal("approval changed the candidate or accepted work")
	}
	main, _ := h.coordination.read(t.Context(), "teams/alpha/shared/tasks/main/meta.json")
	if main["tasks"].([]any)[1].(map[string]any)["status"] != "planned" {
		t.Fatal("approval alone started downstream work")
	}
	w, res = callNativeOperation(h, leader, begin)
	if w.Code != 200 || res["mode"] != "execute" {
		t.Fatalf("legacy ledger stuck after human approval: %s", w.Body.String())
	}
	acceptPlannedCandidate(t, h, leader, id, sub)
	if check().Status != "completed" {
		t.Fatal("independent Leader acceptance missing")
	}
	main, _ = h.coordination.read(t.Context(), "teams/alpha/shared/tasks/main/meta.json")
	if main["tasks"].([]any)[1].(map[string]any)["status"] != "assigned" {
		t.Fatal("downstream never resumed")
	}
	if coordinationMap(coordinationMap(main, "task_plan"), "pending_reviews")[id] != nil || coordinationMap(read(), "task_review")["note"] != "Independent business validation passed" {
		t.Fatal("accepted evidence belongs in the task record")
	}
	call(leader, false, sub, approved, 409)
}

func TestNativeRecoverOnlyUnstartedAssignmentOnCurrentWorker(t *testing.T) {
	h, store, _ := nativeOperationFixture(t)
	caller := &authpkg.CallerIdentity{Username: "worker-cr", Role: authpkg.RoleWorker, Team: "alpha"}
	matrix := service.WorkerMatrixStore{Storage: store}
	if _, _, err := matrix.Start(t.Context(), "worker-runtime", service.WorkerStart{InstanceID: "instance-1", ProcessID: "canonical-process", Runtime: "qwenpaw"}, ""); err != nil {
		t.Fatal(err)
	}
	key := "teams/alpha/shared/tasks/t1/meta.json"
	execution := map[string]any{"generation": 1, "instance_id": "instance-1", "process_id": "canonical-process", "state": "active"}
	child := map[string]any{"task_id": "t1", "assigned_to": "worker-cr", "team_id": "alpha", "task_kind": "execution", "status": "assigned", "notifyTxn": "unchanged", "execution": execution}
	putTask(store, key, child)
	args := map[string]any{"action": "begin", "taskId": "t1"}
	request := map[string]any{"mode": "begin", "arguments": args}
	w, first := callNativeOperation(h, caller, request)
	if first["mode"] != "execute" {
		t.Fatal(w.Body.String())
	}
	if _, res := callNativeOperation(h, caller, request); res["mode"] != "verify" {
		t.Fatal("raced a started operation")
	}
	_, _ = callNativeOperation(h, caller, map[string]any{"mode": "unknown", "operationId": first["operationId"], "arguments": args})
	execution["generation"] = 2
	child["status"] = "in_progress"
	putTask(store, key, child)
	if _, res := callNativeOperation(h, caller, request); res["mode"] != "verify" {
		t.Fatal("reopened active work")
	}
	child["status"] = "assigned"
	putTask(store, key, child)
	w, res := callNativeOperation(h, caller, request)
	if res["mode"] != "execute" || res["operationId"] == first["operationId"] {
		t.Fatalf("worker recovery: %s", w.Body.String())
	}
}
