package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func callMainAmend(h *TaskHandler, caller *authpkg.CallerIdentity, input taskAmendRequest) *httptest.ResponseRecorder {
	body, _ := json.Marshal(input)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/main/amend", strings.NewReader(string(body)))
	r.SetPathValue("id", "main")
	w := httptest.NewRecorder()
	h.AmendTask(w, withCaller(r, caller))
	return w
}

func TestLeaderCanAddMissingReviewAfterAutomaticHandoff(t *testing.T) {
	h, store, leader, matrix := taskPlanFixture(t)
	plan := planRequest()
	plan.Nodes = plan.Nodes[:1]
	if w := callPlan(h, leader, plan); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	develop := taskPlanExecutionID("alpha", "main", "A")
	submitPlannedCandidate(t, h, store, develop, "worker-cr", "Draft PR at the frozen commit")
	input := taskAmendRequest{Spec: "Verify the published Draft PR", Note: "Independent review was omitted",
		ReplacementNodes: []taskPlanNode{{ID: "review", AssignedTo: "second-cr", Spec: "Review the frozen source", DependsOn: []string{}}}}
	worker := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "worker-cr", Team: "alpha"}
	if w := callMainAmend(h, worker, input); w.Code != 403 {
		t.Fatalf("worker can change plan: %d %s", w.Code, w.Body.String())
	}
	foreign := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: leader.Username, Team: "foreign"}
	if w := callMainAmend(h, foreign, input); w.Code < 400 {
		t.Fatalf("other Team can change plan: %d %s", w.Code, w.Body.String())
	}
	var response struct {
		Task           taskResource `json:"task"`
		CorrectionID   string       `json:"correctionId"`
		DispatchStatus string       `json:"dispatchStatus"`
	}
	if matrix.joined["@second:test"] {
		t.Fatal("reviewer should be absent from the original room")
	}
	matrix.joinBlocked = "second-token"
	w := callMainAmend(h, leader, input)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.DispatchStatus != "pending" || response.Task.Nodes[1].Status != "planned" {
		t.Fatalf("assigned a reviewer before joining the room: %d %s", w.Code, w.Body.String())
	}
	matrix.joinBlocked = ""
	for range 2 {
		w := callMainAmend(h, leader, input)
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.CorrectionID == "" {
			t.Fatalf("correction failed: %d %s", w.Code, w.Body.String())
		}
	}
	if len(response.Task.Nodes) != 2 || response.Task.Nodes[0].TaskID != develop || response.Task.Nodes[0].Status != "completed" {
		t.Fatalf("original accepted work changed: %+v", response.Task.Nodes)
	}
	if !matrix.joined["@second:test"] {
		t.Fatal("late reviewer never joined the original task room")
	}
	reviewNode := response.Task.Nodes[1]
	if len(reviewNode.DependsOn) != 0 || len(reviewNode.AcceptedIDs) != 1 || reviewNode.AcceptedIDs[0] != develop {
		t.Fatalf("review did not inherit the accepted result: %+v", reviewNode)
	}
	review := reviewNode.TaskID
	if w := callTaskComplete(h, leader, "Missing review"); w.Code != 409 {
		t.Fatalf("review did not gate completion: %d %s", w.Code, w.Body.String())
	}
	submitPlannedCandidate(t, h, store, review, "second-cr", "Independent review passed")
	if w := callTaskComplete(h, leader, "Reviewed Draft PR"); w.Code != 200 {
		t.Fatalf("corrected plan did not complete: %d %s", w.Code, w.Body.String())
	}
}

func TestLeaderMainAmendmentReopensClosedTaskWithoutRewritingHistory(t *testing.T) {
	for _, closed := range []string{"completed", "cancelled"} {
		t.Run(closed, func(t *testing.T) {
			h, store, leader, _ := taskPlanFixture(t)
			plan := planRequest()
			plan.Nodes = plan.Nodes[:1]
			if w := callPlan(h, leader, plan); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			oldID := taskPlanExecutionID("alpha", "main", "A")
			var oldCompletion string
			if closed == "completed" {
				submitPlannedCandidate(t, h, store, oldID, "worker-cr", "The original delivery")
				w := callTaskComplete(h, leader, "Published report")
				var completion struct{ Task taskResource }
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &completion) != nil {
					t.Fatal(w.Body.String())
				}
				oldCompletion = completion.Task.CompletionID
			} else if w := callMainCancellation(h, leader, "Original request withdrawn"); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			const oldKey = "teams/alpha/shared/tasks/"
			before, _ := store.GetObject(t.Context(), oldKey+oldID+"/meta.json")
			input := taskAmendRequest{Spec: "Check and report the correction", Note: "The requester asked to continue",
				ReplacementNodes: []taskPlanNode{{ID: "review", AssignedTo: "second-cr", Spec: "Verify the corrected result", DependsOn: []string{}}}}
			w := callMainAmend(h, leader, input)
			var correction struct {
				Task         taskResource
				CorrectionID string
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &correction) != nil || correction.Task.Status != "in_progress" || correction.Task.CompletionID != "" {
				t.Fatalf("cannot reopen %s Task: %d %s", closed, w.Code, w.Body.String())
			}
			after, _ := store.GetObject(t.Context(), oldKey+oldID+"/meta.json")
			if string(before) != string(after) {
				t.Fatal("correction changed the previous execution record")
			}
			main, _ := h.coordination.read(t.Context(), oldKey+"main/meta.json")
			previous := coordinationMap(coordinationMap(main, "task_plan_amendments"), correction.CorrectionID)
			if previous["from"] != closed || (closed == "completed" && previous["task_completion"] == nil) || (closed == "cancelled" && previous["task_cancellation"] == nil) {
				t.Fatalf("previous closure was not retained: %+v", previous)
			}
			last := correction.Task.Nodes[len(correction.Task.Nodes)-1]
			submitPlannedCandidate(t, h, store, last.TaskID, "second-cr", "New review evidence")
			w = callTaskComplete(h, leader, "Published report")
			var completion struct{ Task taskResource }
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &completion) != nil || completion.Task.CompletionID == oldCompletion {
				t.Fatalf("new delivery did not receive a new receipt: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestNativeMainAmendmentRecoversAfterLostResponse(t *testing.T) {
	h, _, leader := nativeOperationFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	nodes := []taskPlanNode{{ID: "review", AssignedTo: "second-cr", Spec: "Review", DependsOn: []string{}}}
	input := taskAmendRequest{Spec: "Add missing review", Note: "Preserve the business result", ReplacementNodes: nodes}
	arguments := map[string]any{"action": "amend", "taskId": "main", "spec": input.Spec, "note": input.Note, "replacementNodes": nodes}
	begin := map[string]any{"mode": "begin", "arguments": arguments}
	w, claim := callNativeOperation(h, leader, begin)
	if w.Code != 200 || claim["mode"] != "execute" {
		t.Fatalf("native correction admission: %d %s", w.Code, w.Body.String())
	}
	if w := callMainAmend(h, leader, input); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	w, recovered := callNativeOperation(h, leader, begin)
	if w.Code != 200 || recovered["mode"] != "recovered" || recovered["operationId"] != claim["operationId"] || coordinationString(coordinationMap(recovered, "result"), "correctionId") == "" {
		t.Fatalf("native correction receipt unavailable: %d %s", w.Code, w.Body.String())
	}
}

func TestLeaderCanContinueTaskWithdrawnBeforePlanning(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if w := callMainCancellation(h, leader, "Withdraw before assigning work"); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	input := taskAmendRequest{Spec: "Proceed with the original request", Note: "The requester asked to continue",
		ReplacementNodes: []taskPlanNode{{ID: "first", AssignedTo: "worker-cr", Spec: "Start work", DependsOn: []string{}}}}
	const key = "teams/alpha/shared/tasks/main/meta.json"
	main, _ := h.coordination.read(t.Context(), key)
	main["task_archived"], main["task_deleting"] = true, true
	putTask(store, key, main)
	if w := callMainAmend(h, leader, input); w.Code != 409 {
		t.Fatal("resumed a deleting task")
	}
	delete(main, "task_deleting")
	putTask(store, key, main)
	w := callMainAmend(h, leader, input)
	var resumed struct{ Task taskResource }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &resumed) != nil || len(resumed.Task.Nodes) != 1 || resumed.Task.Status != "in_progress" {
		t.Fatalf("cannot start withdrawn Task: %d %s", w.Code, w.Body.String())
	}
	main, _ = h.coordination.read(t.Context(), key)
	if main["task_archived"] != nil || main["task_cancellation"] != nil {
		t.Fatal("resumed task retained terminal state")
	}
	submitPlannedCandidate(t, h, store, resumed.Task.Nodes[0].TaskID, "worker-cr", "First delivery")
	if w := callTaskComplete(h, leader, "Finished after resuming"); w.Code != 200 {
		t.Fatalf("resumed Task did not complete: %d %s", w.Code, w.Body.String())
	}
}

func TestMainCorrectionCannotRedispatchActiveSteps(t *testing.T) {
	h, _, leader, _ := taskPlanFixture(t)
	plan := planRequest()
	if w := callPlan(h, leader, plan); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	input := taskAmendRequest{Spec: "Change the existing plan", Note: "Drop the final step", ReplacementNodes: plan.Nodes[:1]}
	conflict := func() {
		t.Helper()
		if w := callMainAmend(h, leader, input); w.Code != 409 || !strings.Contains(w.Body.String(), "only add steps") {
			t.Fatalf("expected no duplicate dispatch, got %d %s", w.Code, w.Body.String())
		}
	}
	conflict()
	input.ReplacementNodes[0].ID = "extra"
	for i := 0; i < 2; i++ {
		if w := callMainAmend(h, leader, input); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	input.Note = "Different request for the same active step"
	conflict()
}

func TestMainAmendSelectedInputsAndRework(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	plan := planRequest()
	plan.Nodes = plan.Nodes[:2]
	if w := callPlan(h, leader, plan); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	a := taskPlanExecutionID("alpha", "main", "A")
	b := taskPlanExecutionID("alpha", "main", "B")
	submission := submitPlannedCandidate(t, h, store, a, "worker-cr", "Frozen source")
	request := taskAmendRequest{Spec: "Review", Note: "Add checks", ReplacementNodes: []taskPlanNode{
		{ID: "review", AssignedTo: "second-cr", Spec: "Read A", DependsOn: []string{}},
		{ID: "independent", AssignedTo: "worker-cr", Spec: "No prior inputs", DependsOn: []string{}, AcceptedInputIDs: []string{}},
		{ID: "verify", AssignedTo: "worker-cr", Spec: "Verify review", DependsOn: []string{"review"}},
	}}
	for _, refs := range [][]string{{b}, {"foreign"}, {a, a}} {
		request.ReplacementNodes[0].AcceptedInputIDs = refs
		if w := callMainAmend(h, leader, request); w.Code != 400 {
			t.Fatalf("invalid inputs %v: %d %s", refs, w.Code, w.Body.String())
		}
	}
	submitPlannedCandidate(t, h, store, b, "second-cr", "Unrelated")
	request.ReplacementNodes[0].AcceptedInputIDs = []string{a}
	var result struct{ Task taskResource }
	w := callMainAmend(h, leader, request)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Task.Nodes) != 5 {
		t.Fatal(w.Body.String())
	}
	nodes := result.Task.Nodes
	independent, review, verify := nodes[2], nodes[3], nodes[4]
	if independent.Title != "independent" || review.Title != "review" || verify.Title != "verify" {
		t.Fatal("unexpected correction order")
	}
	if len(review.DependsOn) != 0 || len(independent.DependsOn)+len(independent.AcceptedIDs) != 0 ||
		len(verify.DependsOn) != 1 || verify.DependsOn[0] != review.TaskID || verify.Status != "planned" {
		t.Fatalf("unexpected scheduling edges: %+v", nodes)
	}
	key := "teams/alpha/shared/tasks/" + review.TaskID + "/meta.json"
	child, err := h.coordination.read(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/begin", nil)
	inputs, _, err := h.taskBeginInputs(r, key, child, nil)
	if err != nil || len(inputs) != 1 || !inputs[0].ReadOnly || inputs[0].TaskID != a ||
		inputs[0].SubmissionID != submission || len(inputs[0].Files) != 1 {
		t.Fatalf("selected frozen input: %+v %v", inputs, err)
	}
	var replay struct{ Task taskResource }
	w = callTaskRework(h, leader, a, submission)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &replay) != nil || len(replay.Task.Nodes) != 5 {
		t.Fatal(w.Body.String())
	}
	fresh := replay.Task.Nodes
	if fresh[3].ReworkOf != review.TaskID || fresh[4].ReworkOf != verify.TaskID ||
		fresh[2].TaskID != independent.TaskID || len(fresh[3].AcceptedIDs) != 0 ||
		len(fresh[3].DependsOn) != 1 || fresh[3].DependsOn[0] != fresh[0].TaskID || fresh[3].Status != "planned" {
		t.Fatalf("unsafe replay: %+v", fresh)
	}
	if _, _, err := h.taskBeginInputs(r, key, child, nil); err == nil {
		t.Fatal("superseded consumer retained access")
	}
}

func TestNativeCorrectionCanFixInvalidInputBeforeDispatch(t *testing.T) {
	h, store, leader := nativeOperationFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	accepted := taskPlanExecutionID("alpha", "main", "A")
	submitPlannedCandidate(t, h, store, accepted, "worker-cr", "Approved input")
	nodes := []taskPlanNode{{ID: "review", AssignedTo: "second-cr", Spec: "Review", DependsOn: []string{}, AcceptedInputIDs: []string{"old-execution"}}}
	input := taskAmendRequest{Spec: "Review", Note: "Add a review", ReplacementNodes: nodes}
	args := map[string]any{"action": "amend", "taskId": "main", "spec": input.Spec, "note": input.Note, "replacementNodes": nodes}
	begin := map[string]any{"mode": "begin", "arguments": args}
	for _, source := range []string{"old-execution", "A", taskPlanExecutionID("alpha", "main", "B")} {
		nodes[0].AcceptedInputIDs = []string{source}
		w, result := callNativeOperation(h, leader, begin)
		if w.Code != 409 || result["effect"] != "none" || result["error"] != "invalid_task_target" {
			t.Fatalf("bad source %q got %d %s", source, w.Code, w.Body.String())
		}
	}
	if keys, err := store.ListObjects(t.Context(), "control/task-native/"); err != nil || len(keys) > 0 {
		t.Fatalf("invalid input reserved an operation: %v %v", keys, err)
	}
	nodes[0].AcceptedInputIDs = []string{accepted}
	if w, result := callNativeOperation(h, leader, begin); w.Code != 200 || result["mode"] != "execute" {
		t.Fatal(w.Body.String())
	}
	if w := callMainAmend(h, leader, input); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w, result := callNativeOperation(h, leader, begin); w.Code != 200 || result["mode"] != "recovered" {
		t.Fatal(w.Body.String())
	}
}
