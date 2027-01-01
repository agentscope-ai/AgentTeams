package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func callTaskRework(h *TaskHandler, caller *authpkg.CallerIdentity, id, submission string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"submissionId": submission, "note": "QA found an upstream defect", "spec": "Keep the interface and correct rounding"})
	r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+id+"/rework", strings.NewReader(string(body)))
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	h.ReworkTask(w, withCaller(r, caller))
	return w
}

func TestTaskReworkPreservesStepsAndReplaysTransitiveConsumers(t *testing.T) {
	h, store, leader, mx := taskPlanFixture(t)
	input := planRequest()
	input.Nodes = append(input.Nodes, taskPlanNode{ID: "D", AssignedTo: "second-cr", Spec: "Verify integration", DependsOn: []string{"C"}})
	if w := callPlan(h, leader, input); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	a, b, c, d := taskPlanExecutionID("alpha", "main", "A"), taskPlanExecutionID("alpha", "main", "B"), taskPlanExecutionID("alpha", "main", "C"), taskPlanExecutionID("alpha", "main", "D")
	submission := submitPlannedCandidate(t, h, store, a, "worker-cr", "Old input")
	submitPlannedCandidate(t, h, store, b, "second-cr", "Unchanged input")
	submitPlannedCandidate(t, h, store, c, "worker-cr", "Old integration")
	taskKey := func(id string) string { return "teams/alpha/shared/tasks/" + id + "/meta.json" }
	oldA, _ := store.GetObject(t.Context(), taskKey(a))
	worker := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "second-cr", Team: "alpha"}
	oldD, _ := h.coordination.read(t.Context(), taskKey(d))
	oldD["execution"] = map[string]any{"generation": 1, "instance_id": "instance-1", "process_id": "process-1", "state": "active"}
	putTask(store, taskKey(d), oldD)
	req := httptest.NewRequest(http.MethodPost, "/begin", nil)
	req.SetPathValue("id", d)
	req.Header.Set("X-AgentTeams-Process-ID", "process-1")
	begun := httptest.NewRecorder()
	h.BeginTask(begun, withCaller(req, worker))
	if begun.Code != 200 {
		t.Fatalf("old execution failed to start: %d %s", begun.Code, begun.Body.String())
	}

	for _, caller := range []*authpkg.CallerIdentity{{Role: authpkg.RoleWorker, Username: "worker-cr", Team: "alpha"}, leader} {
		expected := 409
		if caller != leader {
			expected = 403
		}
		if w := callTaskRework(h, caller, a, "stale-submission"); w.Code != expected {
			t.Fatalf("invalid rework: %d %s", w.Code, w.Body.String())
		}
	}

	var result struct {
		Task taskResource `json:"task"`
	}
	for i := 0; i < 2; i++ {
		w := callTaskRework(h, leader, a, submission)
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatalf("rework: %d %s", w.Code, w.Body.String())
		}
	}
	nodes := map[string]taskPlanNodeResource{}
	for _, node := range result.Task.Nodes {
		nodes[node.ID] = node
	}
	if len(nodes) != 4 || mx.creates != 1 || nodes["A"].TaskID == a || nodes["B"].TaskID != b || nodes["B"].Status != "completed" || nodes["C"].TaskID == c || nodes["D"].TaskID == d {
		t.Fatalf("logical steps or unaffected branch changed: %+v", nodes)
	}
	a2, c2, d2 := nodes["A"].TaskID, nodes["C"].TaskID, nodes["D"].TaskID
	if nodes["A"].ReworkOf != a || nodes["C"].ReworkOf != c || nodes["D"].ReworkOf != d {
		t.Fatalf("previous executions are not linked: %+v", nodes)
	}
	assertPlannedTaskWaiting(t, store, taskKey(c2))
	assertPlannedTaskWaiting(t, store, taskKey(d2))
	recoverable, err := h.recovery.discoverRecoverableTasks(t.Context(), worker)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range recoverable {
		if string(task.Task["task_id"]) == `"`+d+`"` {
			t.Fatal("old execution remained eligible for recovery")
		}
	}
	stale, _ := store.GetObject(t.Context(), taskKey(d))
	req = httptest.NewRequest(http.MethodPost, "/execution", strings.NewReader(`{"action":"claim","instance_id":"instance-1","process_id":"process-1"}`))
	req.SetPathValue("id", d)
	req.Header.Set("If-Match", contentETag(stale))
	w := httptest.NewRecorder()
	h.recovery.UpdateExecution(w, withCaller(req, worker))
	if w.Code != 409 || !strings.Contains(w.Body.String(), "superseded by rework") {
		t.Fatalf("old execution was recoverable: %d %s", w.Code, w.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/files?name=stale.txt&kind=output", strings.NewReader("old output"))
	req.SetPathValue("id", d)
	req.Header.Set("X-AgentTeams-Process-ID", "process-1")
	w = httptest.NewRecorder()
	h.PublishTaskFile(w, withCaller(req, worker))
	if w.Code != 409 || !strings.Contains(w.Body.String(), "superseded by rework") {
		t.Fatalf("old execution could publish: %d %s", w.Code, w.Body.String())
	}
	submitPlannedCandidate(t, h, store, a2, "worker-cr", "Corrected cents")
	assertPlannedTaskWaiting(t, store, taskKey(d2))
	submitPlannedCandidate(t, h, store, c2, "worker-cr", "Corrected integration")
	submitPlannedCandidate(t, h, store, d2, "second-cr", "Verified new integration")
	if w := callTaskCompleteWithOutputs(t, h, leader, "Corrected outputs accepted"); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Task.Artifacts) != 4 {
		t.Fatalf("old outputs leaked into final delivery: %d %s", w.Code, w.Body.String())
	}
	for _, artifact := range result.Task.Artifacts {
		if artifact.TaskID == a || artifact.TaskID == c || artifact.TaskID == d {
			t.Fatalf("final delivery contains old output: %+v", artifact)
		}
	}
	savedA, _ := store.GetObject(t.Context(), taskKey(a))
	if string(savedA) != string(oldA) {
		t.Fatal("rework changed the original accepted execution")
	}
}

func TestTaskReworkCreatesNewReadinessReceiptAndKeepsApprovalGate(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	input := planRequest()
	input.Nodes = input.Nodes[:1]
	input.Nodes[0].RequireHumanApproval = true
	if w := callPlan(h, leader, input); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	submission := submitPlannedCandidate(t, h, store, id, "worker-cr", "Previous output")
	h.oss = &mcLikeOSS{Memory: store}
	approve := func(id string) {
		t.Helper()
		key := "teams/alpha/shared/tasks/" + id + "/meta.json"
		child, err := h.coordination.read(t.Context(), key)
		if err != nil || child["decision_class"] != "r1" {
			t.Fatalf("missing approval requirement on %s: %v", id, err)
		}
		human := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha"}}
		// Resolve the existing request in place, as a Dashboard metadata edit would.
		record := child["attention"].([]any)[0].(map[string]any)
		if record["submissionId"] != child["submission_id"] || record["resolved"] != false {
			t.Fatal("rework must have a fresh approval for its own candidate")
		}
		record["resolved"], record["resolvedRole"], record["resolvedActor"] = true, "human", "human:alice"
		record["resolvedVia"], record["resolvedAt"] = "dashboard", record["requestedAt"]
		if res := putTaskMetaRequest(t, h, id, taskMetaETag(t, store, key), taskMetaBody(child), human); res.Code != 200 {
			t.Fatalf("approve %s: %d %s", id, res.Code, res.Body.String())
		}
	}
	approve(id)
	acceptPlannedCandidate(t, h, leader, id, submission)
	const mainKey = "teams/alpha/shared/tasks/main/meta.json"
	main, _ := h.coordination.read(t.Context(), mainKey)
	first := coordinationMap(coordinationMap(main, "task_notifications"), "ready")
	firstID := coordinationString(first, "event_id")
	if firstID == "" {
		t.Fatal("original ready notification has no receipt")
	}
	var result struct {
		Task taskResource `json:"task"`
	}
	if w := callTaskRework(h, leader, id, submission); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("first rework: %d %s", w.Code, w.Body.String())
	}
	secondID := result.Task.Nodes[0].TaskID
	newSubmission := submitPlannedCandidate(t, h, store, secondID, "worker-cr", "Corrected output")
	approve(secondID)
	acceptPlannedCandidate(t, h, leader, secondID, newSubmission)
	main, _ = h.coordination.read(t.Context(), mainKey)
	next := coordinationMap(coordinationMap(main, "task_notifications"), "ready")
	newReadyID := coordinationString(next, "event_id")
	if newReadyID == "" || newReadyID == firstID {
		t.Fatalf("ready notification reused the old round: %+v", next)
	}
	if w := callTaskRework(h, leader, secondID, newSubmission); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("second rework: %d %s", w.Code, w.Body.String())
	}
	thirdID := result.Task.Nodes[0].TaskID
	latestSubmission := submitPlannedCandidate(t, h, store, thirdID, "worker-cr", "Requires new approval")
	body, _ := json.Marshal(taskReviewRequest{SubmissionID: latestSubmission, Note: "Looks correct"})
	req := httptest.NewRequest(http.MethodPost, "/accept", strings.NewReader(string(body)))
	req.SetPathValue("id", thirdID)
	w := httptest.NewRecorder()
	h.ReviewTask(true)(w, withCaller(req, leader))
	if w.Code != 409 || !strings.Contains(w.Body.String(), "human approval") {
		t.Fatalf("rework bypassed human approval: %d %s", w.Code, w.Body.String())
	}
	approve(thirdID)
	acceptPlannedCandidate(t, h, leader, thirdID, latestSubmission)
}

func TestNativeReworkCanReadBackTheCommittedRoundAfterLosingTheResponse(t *testing.T) {
	h, store, leader := nativeOperationFixture(t)
	plan := planRequest()
	plan.Nodes = plan.Nodes[:1]
	if w := callPlan(h, leader, plan); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	old := taskPlanExecutionID("alpha", "main", "A")
	submission := submitPlannedCandidate(t, h, store, old, "worker-cr", "Old output")
	args := map[string]any{"action": "rework", "taskId": old, "submissionId": submission,
		"spec": "Keep the interface and correct rounding", "note": "QA found an upstream defect"}
	begin := map[string]any{"mode": "begin", "arguments": args}
	w, claim := callNativeOperation(h, leader, begin)
	if w.Code != 200 || claim["mode"] != "execute" {
		t.Fatalf("native rework admission: %d %s", w.Code, w.Body.String())
	}
	w, retried := callNativeOperation(h, leader, begin)
	if w.Code != 200 || retried["mode"] != "execute" || retried["operationId"] != claim["operationId"] {
		t.Fatalf("uncommitted rework lost its operation identity: %d %s", w.Code, w.Body.String())
	}
	if w := callTaskRework(h, leader, old, submission); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	// A different request against the archived execution must not claim
	// the original receipt or prevent its recovery.
	note := args["note"]
	args["note"] = "Different request"
	if w, result := callNativeOperation(h, leader, begin); w.Code != 409 || result["effect"] != "none" || result["error"] != "invalid_task_target" {
		t.Fatalf("archived execution: %d %s", w.Code, w.Body.String())
	}
	args["note"] = note
	w, recovered := callNativeOperation(h, leader, begin)
	result := coordinationMap(recovered, "result")
	if w.Code != 200 || recovered["mode"] != "recovered" || result["reworkedTaskId"] != old || result["reworkId"] == "" {
		t.Fatalf("rework receipt failed readback: %d %s", w.Code, w.Body.String())
	}
}

func TestRepeatedReworkWhileAnotherPublishIsActive(t *testing.T) {
	h, store, leader, mx := taskPlanFixture(t)
	plan := taskPlanRequest{Nodes: []taskPlanNode{
		{ID: "parallel", AssignedTo: "second-cr", Spec: "Publish the independent package", DependsOn: []string{}},
		{ID: "fix", AssignedTo: "worker-cr", Spec: "Implement the change", DependsOn: []string{}},
		{ID: "qa", AssignedTo: "second-cr", Spec: "Test the change", DependsOn: []string{"fix"}},
		{ID: "review", AssignedTo: "worker-cr", Spec: "Review evidence", DependsOn: []string{"qa"}},
		{ID: "publish", AssignedTo: "second-cr", Spec: "Update the original PR", DependsOn: []string{"review"}},
	}}
	if w := callPlan(h, leader, plan); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	ids := map[string]string{}
	for _, n := range plan.Nodes {
		ids[n.ID] = taskPlanExecutionID("alpha", "main", n.ID)
	}
	submitPlannedAfterBegin(t, h, store, ids["parallel"], "second-cr", "Independent delivery", true, func() {
		for round := 0; round <= 4; round++ {
			var sub string
			for _, n := range plan.Nodes[1:] {
				receipt := submitPlannedCandidate(t, h, store, ids[n.ID], n.AssignedTo, n.Spec+strings.Repeat("!", round))
				if n.ID == "fix" {
					sub = receipt
				}
			}
			if round == 4 {
				break
			}
			w := callTaskRework(h, leader, ids["fix"], sub)
			var result struct {
				Task taskResource `json:"task"`
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
				t.Fatal(w.Body.String())
			}
			if len(result.Task.Nodes) != len(plan.Nodes) || mx.creates != 1 {
				t.Fatalf("plan or room grew at round %d", round)
			}
			for _, n := range result.Task.Nodes {
				if n.ID == "parallel" {
					if n.TaskID != ids[n.ID] || n.Status != "in_progress" {
						t.Fatalf("interrupted independent delivery: %+v", n)
					}
					continue
				}
				if n.ReworkOf != ids[n.ID] || n.TaskID == ids[n.ID] {
					t.Fatalf("unexpected replacement: %+v", n)
				}
				ids[n.ID] = n.TaskID
			}
		}
	})
	main, err := h.coordination.read(t.Context(), "teams/alpha/shared/tasks/main/meta.json")
	if err != nil || len(coordinationMap(main, "task_attempts")) != 16 {
		t.Fatalf("lost previous attempts: %v", err)
	}
	if w := callTaskCompleteWithOutputs(t, h, leader, "Latest versions accepted"); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
}
