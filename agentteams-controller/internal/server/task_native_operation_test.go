package server

import (
	"context"
	"encoding/json"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func callNativeOperation(h *TaskHandler, caller *authpkg.CallerIdentity, request map[string]any) (*httptest.ResponseRecorder, map[string]any) {
	data, _ := json.Marshal(request)
	r := httptest.NewRequest("POST", "/api/v1/tasks/native-operations", strings.NewReader(string(data)))
	w := httptest.NewRecorder()
	r.Header.Set("X-AgentTeams-Process-ID", "canonical-process")
	h.NativeTaskOperation(w, withCaller(r, caller))
	var result map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &result)
	return w, result
}

func TestNativeMainAmendIsRejectedBeforeRecordingIntent(t *testing.T) {
	h, store, caller := nativeOperationFixture(t)
	w, result := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": map[string]any{
		"action": "amend", "taskId": "main", "spec": "updated", "note": "change",
	}})
	if w.Code != 409 || result["effect"] != "none" || result["error"] != "invalid_task_target" {
		t.Fatalf("invalid main amendment: %d %s", w.Code, w.Body.String())
	}
	keys, err := store.ListObjects(t.Context(), "control/task-native/")
	if err != nil || len(keys) != 0 {
		t.Fatalf("rejected amendment left a fence: %v %v", keys, err)
	}
}

func TestNativeAcceptOfNonSuccessDoesNotFenceRejection(t *testing.T) {
	h, store, caller := nativeOperationFixture(t)
	submission := strings.Repeat("a", 64)
	putTask(store, "teams/alpha/shared/tasks/exec-one/meta.json", map[string]any{
		"task_id": "exec-one", "task_kind": "execution", "main_task_id": "main", "team_id": "alpha",
		"assigned_to": "worker-cr", "status": "submitted", "submission_id": submission, "result_status": "REVISION_NEEDED",
	})
	request := map[string]any{"mode": "begin", "arguments": map[string]any{
		"action": "accept", "taskId": "exec-one", "submissionId": submission, "note": "Review recorded",
	}}
	w, result := callNativeOperation(h, caller, request)
	if w.Code != http.StatusConflict || result["effect"] != "none" || result["error"] != "invalid_task_target" {
		t.Fatalf("invalid acceptance: %d %s", w.Code, w.Body.String())
	}
	keys, err := store.ListObjects(t.Context(), "control/task-native/")
	if err != nil || len(keys) != 0 {
		t.Fatalf("invalid acceptance left an operation fence: %v %v", keys, err)
	}
	request["arguments"].(map[string]any)["action"] = "reject"
	w, result = callNativeOperation(h, caller, request)
	if w.Code != http.StatusOK || result["mode"] != "execute" {
		t.Fatalf("corrected rejection was not admitted: %d %s", w.Code, w.Body.String())
	}
}

func TestNativeUnknownAcceptRetainsFenceUnlessCandidateCouldNeverBeAccepted(t *testing.T) {
	for _, tc := range []struct {
		name, result, recordedSubmission, want string
	}{
		{"same non-success", "BLOCKED", strings.Repeat("a", 64), "execute"},
		{"different submission", "BLOCKED", strings.Repeat("b", 64), "verify"},
		{"successful candidate", "SUCCESS", strings.Repeat("a", 64), "verify"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, store, caller := nativeOperationFixture(t)
			submission := strings.Repeat("a", 64)
			putTask(store, "teams/alpha/shared/tasks/exec-one/meta.json", map[string]any{
				"task_id": "exec-one", "task_kind": "execution", "main_task_id": "main", "team_id": "alpha",
				"assigned_to": "worker-cr", "status": "submitted", "submission_id": submission, "result_status": tc.result,
			})
			args := map[string]any{"action": "reject", "taskId": "exec-one", "submissionId": submission, "note": "Revision needed"}
			_, begun := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
			keys, err := store.ListObjects(t.Context(), "control/task-native/")
			if err != nil || len(keys) != 1 {
				t.Fatalf("ledger fixture unavailable: %v %v", keys, err)
			}
			key := "control/task-native/" + keys[0]
			data, err := store.GetObject(t.Context(), key)
			var previous canonicalNativeOperation
			if err != nil || json.Unmarshal(data, &previous) != nil {
				t.Fatal("ledger fixture unavailable", err)
			}
			previous.Action, previous.State, previous.SubmissionID = "accept", "unknown", tc.recordedSubmission
			data, _ = json.Marshal(previous)
			if err := store.PutObject(t.Context(), key, data); err != nil {
				t.Fatal(err)
			}
			w, result := callNativeOperation(h, caller, map[string]any{"mode": "admit", "arguments": map[string]any{"action": "get", "taskId": "exec-one"}})
			if w.Code != 200 || result["mode"] != "admitted" || result["operationId"] != nil || result["result"] != nil {
				t.Fatalf("inspection should grant no execution or prior result: %d %s", w.Code, w.Body.String())
			}
			w, result = callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
			if w.Code != 200 || result["mode"] != tc.want || (tc.want == "execute" && result["operationId"] == begun["operationId"]) {
				t.Fatalf("wrong mutation fence after inspection: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestNativeUnknownMainAmendDoesNotFenceTheNextValidOperation(t *testing.T) {
	h, store, caller := nativeOperationFixture(t)
	args := map[string]any{"action": "plan", "taskId": "main", "nodes": planRequest().Nodes}
	_, begun := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	keys, _ := store.ListObjects(t.Context(), "control/task-native/")
	if len(keys) != 1 {
		t.Fatal(keys)
	}
	ledgerKey := "control/task-native/" + keys[0]
	raw, err := store.GetObject(t.Context(), ledgerKey)
	var previous canonicalNativeOperation
	if err != nil || json.Unmarshal(raw, &previous) != nil {
		t.Fatal("ledger fixture unavailable", err)
	}
	previous.Action, previous.State = "amend", "unknown"
	// Simulate the old adapter's uncertain receipt for an operation that the
	// main-task endpoint cannot execute, rather than trusting a CLI error.
	raw, _ = json.Marshal(previous)
	if err := store.PutObject(t.Context(), ledgerKey, raw); err != nil {
		t.Fatal(err)
	}
	_, admitted := callNativeOperation(h, caller, map[string]any{"mode": "admit", "arguments": map[string]any{"action": "get", "taskId": "main"}})
	if admitted["mode"] != "admitted" {
		t.Fatal(admitted)
	}
	w, next := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if w.Code != 200 || next["mode"] != "execute" || next["operationId"] == begun["operationId"] {
		t.Fatalf("valid operation remains fenced: %d %s", w.Code, w.Body.String())
	}
}
func TestNativePlanSelfAssignmentIsCorrectableWithoutOpeningLedger(t *testing.T) {
	for _, assignee := range []string{"lead-cr", "@lead:test", "user:@lead:test"} {
		t.Run(assignee, func(t *testing.T) {
			h, store, caller := nativeOperationFixture(t)
			input := planRequest()
			input.Nodes[0].AssignedTo = assignee
			args := map[string]any{"action": "plan", "taskId": "main", "nodes": input.Nodes}
			w, rejected := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
			if w.Code != 403 || rejected["effect"] != "none" || rejected["error"] != "invalid_task_plan_assignee" {
				t.Fatalf("self-assigned plan: %d %s", w.Code, w.Body.String())
			}
			keys, err := store.ListObjects(t.Context(), "control/task-native/")
			if err != nil || len(keys) != 0 {
				t.Fatalf("rejected plan left a canonical fence: %v %v", keys, err)
			}
			args["nodes"] = planRequest().Nodes
			w, corrected := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
			if w.Code != 200 || corrected["mode"] != "execute" {
				t.Fatalf("corrected plan: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestNativeOperationUnknownSurvivesNewRequestAndDoesNotAuthorizeReplay(t *testing.T) {
	h, _, caller := nativeOperationFixture(t)
	args := map[string]any{"action": "plan", "taskId": "main", "nodes": planRequest().Nodes}
	w, first := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if w.Code != 200 || first["mode"] != "execute" {
		t.Fatalf("begin: %d %s", w.Code, w.Body.String())
	}
	w, blocked := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if w.Code != 200 || blocked["mode"] != "verify" || blocked["authority"] == nil {
		t.Fatalf("restart: %d %s", w.Code, w.Body.String())
	}
	args["nodes"] = []any{}
	_, blocked = callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if blocked["mode"] != "verify" {
		t.Fatal("changed model arguments bypassed unknown fence")
	}
	w, _ = callNativeOperation(h, caller, map[string]any{"mode": "admit", "arguments": map[string]any{"action": "get", "taskId": "main"}})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
}
func TestUnknownFirstPlanCanResumeOnlyWhileUncommitted(t *testing.T) {
	h, _, caller := nativeOperationFixture(t)
	args := map[string]any{"action": "plan", "taskId": "main", "nodes": planRequest().Nodes}
	request := map[string]any{"mode": "begin", "arguments": args}
	_, first := callNativeOperation(h, caller, request)
	_, mark := callNativeOperation(h, caller, map[string]any{"mode": "unknown", "operationId": first["operationId"], "arguments": args})
	if mark["mode"] != "unknown" {
		t.Fatal(mark)
	}
	_, admit := callNativeOperation(h, caller, map[string]any{"mode": "admit", "arguments": map[string]any{"action": "get", "taskId": "main"}})
	if admit["mode"] != "admitted" {
		t.Fatal(admit)
	}
	_, second := callNativeOperation(h, caller, request)
	if second["mode"] != "execute" || second["operationId"] == first["operationId"] {
		t.Fatal(second)
	}
	if res := callPlan(h, caller, planRequest()); res.Code != 200 {
		t.Fatal(res.Body.String())
	}
	_, _ = callNativeOperation(h, caller, map[string]any{"mode": "unknown", "operationId": second["operationId"], "arguments": args})
	_, blocked := callNativeOperation(h, caller, request)
	if blocked["mode"] != "verify" {
		t.Fatal(blocked)
	}
}

func TestNativeOperationCachesOnlyActualReceiptAndReusesItWithoutMutation(t *testing.T) {
	h, _, caller := nativeOperationFixture(t)
	args := map[string]any{"action": "plan", "taskId": "main", "nodes": planRequest().Nodes}
	_, first := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	plan := callPlan(h, caller, planRequest())
	if plan.Code != 200 {
		t.Fatal(plan.Body.String())
	}
	var receipt map[string]any
	_ = json.Unmarshal(plan.Body.Bytes(), &receipt)
	w, _ := callNativeOperation(h, caller, map[string]any{"mode": "finish", "arguments": args, "operationId": first["operationId"], "result": receipt})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	_, cached := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if cached["mode"] != "recovered" || cached["result"] == nil {
		t.Fatal(cached)
	}
	// Even an unknown callback from a lost finish response cannot erase the cache.
	w, _ = callNativeOperation(h, caller, map[string]any{"mode": "unknown", "arguments": args, "operationId": first["operationId"]})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	_, cached = callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if cached["mode"] != "recovered" {
		t.Fatal(cached)
	}
}
func TestNativeOperationRejectsForeignScopeAndForgedReceipt(t *testing.T) {
	h, _, caller := nativeOperationFixture(t)
	args := map[string]any{"action": "plan", "taskId": "main"}
	_, first := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	w, _ := callNativeOperation(h, caller, map[string]any{"mode": "finish", "arguments": args, "operationId": first["operationId"], "result": map[string]any{"task": map[string]any{"id": "foreign"}}})
	if w.Code < 400 {
		t.Fatal("forged receipt accepted")
	}
	foreign := *caller
	foreign.Team = "other"
	w, _ = callNativeOperation(h, &foreign, map[string]any{"mode": "begin", "arguments": args})
	if w.Code != 404 {
		t.Fatalf("foreign: %d %s", w.Code, w.Body.String())
	}
}
func TestNativeOperationCreationUsesVerifiedSourceScopeAcrossLeaderChanges(t *testing.T) {
	h, _ := taskCreateFixture(t)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "manager"}
	args := map[string]any{"action": "create", "leader": "lead-cr", "title": "Own task", "_nativeSource": map[string]any{"eventId": "$source", "roomId": "!source:test", "userId": "@human:test"}}
	w, _ := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	// Admission must still find this source's durable fence without a Leader.
	delete(args, "leader")
	w, result := callNativeOperation(h, caller, map[string]any{"mode": "admit", "arguments": args})
	if w.Code != 200 || result["mode"] != "verify" {
		t.Fatalf("source admission: %d %s", w.Code, w.Body.String())
	}
}

func TestNativeOperationConcurrentStartsGrantExecutionOnce(t *testing.T) {
	h, _, caller := nativeOperationFixture(t)
	input := map[string]any{"mode": "begin", "arguments": map[string]any{"action": "plan", "taskId": "main", "nodes": planRequest().Nodes}}
	results := make(chan string, 2)
	for range 2 {
		go func() {
			_, body := callNativeOperation(h, caller, input)
			mode, _ := body["mode"].(string)
			results <- mode
		}()
	}
	executed := 0
	for range 2 {
		if <-results == "execute" {
			executed++
		}
	}
	if executed != 1 {
		t.Fatalf("execution leases: %d", executed)
	}
}
func TestNativeOperationGenerationChangeDoesNotReuseNativeBeginPaths(t *testing.T) {
	h, store, caller := nativeOperationFixture(t)
	args := map[string]any{"action": "plan", "taskId": "main", "nodes": planRequest().Nodes}
	_, first := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	actual := callPlan(h, caller, planRequest())
	var receipt map[string]any
	_ = json.Unmarshal(actual.Body.Bytes(), &receipt)
	w, _ := callNativeOperation(h, caller, map[string]any{"mode": "finish", "arguments": args, "operationId": first["operationId"], "result": receipt})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	key := "teams/alpha/shared/tasks/main/meta.json"
	raw, _ := store.GetObject(t.Context(), key)
	var task map[string]any
	_ = json.Unmarshal(raw, &task)
	task["execution"] = map[string]any{"generation": 9007199254740993}
	putTask(store, key, task)
	_, next := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if next["mode"] != "execute" {
		t.Fatal("old-generation receipt reused", next)
	}
}

func TestNativeBeginReceiptCanBeVerifiedAfterGenerationChange(t *testing.T) {
	h, store, caller := nativeOperationFixture(t)
	args := map[string]any{"action": "begin", "taskId": "main"}
	_, first := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	key := "teams/alpha/shared/tasks/main/meta.json"
	raw, _ := store.GetObject(t.Context(), key)
	var task map[string]any
	_ = json.Unmarshal(raw, &task)
	task["status"], task["notifyTxn"] = "in_progress", "same-assignment"
	task["execution"] = map[string]any{"generation": 2}
	putTask(store, key, task)
	receipt := map[string]any{"task": map[string]any{"id": "main", "status": "in_progress", "assignmentId": "same-assignment"}}
	forged := map[string]any{"action": "begin", "taskId": "main", "team": "alpha"}
	w, _ := callNativeOperation(h, caller, map[string]any{"mode": "finish", "arguments": forged, "operationId": first["operationId"], "result": receipt})
	if w.Code != 409 {
		t.Fatalf("changed original arguments verified: %d %s", w.Code, w.Body.String())
	}
	w, verified := callNativeOperation(h, caller, map[string]any{"mode": "finish", "arguments": args, "operationId": first["operationId"], "result": receipt})
	if w.Code != 200 || verified["mode"] != "verified" {
		t.Fatalf("verified acknowledgement stuck after restart: %d %s", w.Code, w.Body.String())
	}
	_, next := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if next["mode"] != "execute" {
		t.Fatal("new generation reused old preparation paths", next)
	}
}

func nativeOperationFixture(t *testing.T) (*TaskHandler, *ossfake.Memory, *authpkg.CallerIdentity) {
	t.Helper()
	h, store, caller, _ := taskPlanFixture(t)
	worker, err := h.coordination.worker(t.Context(), caller.Username)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = (&service.WorkerMatrixStore{Storage: store}).Start(t.Context(), worker.Spec.EffectiveWorkerName(worker.Name), service.WorkerStart{InstanceID: "native-instance", ProcessID: "canonical-process", Runtime: "openclaw"}, "")
	if err != nil {
		t.Fatal(err)
	}
	return h, store, caller
}
func TestNativeOperationRejectsReplacedProcessBeforeRecordingIntent(t *testing.T) {
	h, _, caller := nativeOperationFixture(t)
	input := map[string]any{"mode": "begin", "arguments": map[string]any{"action": "plan", "taskId": "main"}}
	body, _ := json.Marshal(input)
	request := httptest.NewRequest("POST", "/api/v1/tasks/native-operations", strings.NewReader(string(body)))
	request.Header.Set("X-AgentTeams-Process-ID", "old-process")
	response := httptest.NewRecorder()
	h.NativeTaskOperation(response, withCaller(request, caller))
	if response.Code != 409 {
		t.Fatal(response.Code, response.Body.String())
	}
	_, accepted := callNativeOperation(h, caller, input)
	if accepted["mode"] != "execute" {
		t.Fatal("replaced process poisoned current ledger", accepted)
	}
}

// TestNativeOperationFirstBootAcceptsUnregisteredProcess pins Y-29: when no
// start has been registered yet (ActiveStart.InstanceID empty), a presented
// process_id is a first boot, not a replaced process — the fence must not
// reject it before the harness registers the start.
func TestNativeOperationFirstBootAcceptsUnregisteredProcess(t *testing.T) {
	h, _, caller, _ := taskPlanFixture(t)
	input := map[string]any{"mode": "begin", "arguments": map[string]any{"action": "plan", "taskId": "main"}}
	body, _ := json.Marshal(input)
	request := httptest.NewRequest("POST", "/api/v1/tasks/native-operations", strings.NewReader(string(body)))
	request.Header.Set("X-AgentTeams-Process-ID", "first-boot-process")
	response := httptest.NewRecorder()
	h.NativeTaskOperation(response, withCaller(request, caller))
	if response.Code == 409 && strings.Contains(response.Body.String(), "native process was replaced") {
		t.Fatalf("first boot fenced as replaced process: %d %s", response.Code, response.Body.String())
	}
}

func TestNativeOperationInputRefreshPreservesTheSuccessfulNoTaskControlResult(t *testing.T) {
	h, _ := taskCreateFixture(t)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "default"}
	event := func(id, body string) map[string]any {
		return map[string]any{"event_id": id, "room_id": "!source:test", "sender": "@human:test", "type": "m.room.message", "content": map[string]any{"msgtype": "m.text", "body": body}}
	}
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/messages") {
			_ = json.NewEncoder(w).Encode(map[string]any{"chunk": []any{event("$new", "Cancel pending request"), event("$original", "Build a report")}})
		} else {
			_ = json.NewEncoder(w).Encode(event("$original", "Build a report"))
		}
	}))
	defer source.Close()
	h.coordination.deps.MatrixConfig.ServerURL = source.URL
	args := map[string]any{"action": "create", "leader": "lead-cr", "title": "Report", "_nativeSource": map[string]any{"eventId": "$original", "roomId": "!source:test", "userId": "@human:test"}}
	w, started := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	response := callTaskCreate(h, caller, "$original", `{"title":"Report","leader":"lead-cr"}`)
	var control map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &control)
	if control["outcome"] != "input_changed" || control["noTaskRegistered"] != true {
		t.Fatal(response.Body.String())
	}
	w, _ = callNativeOperation(h, caller, map[string]any{"mode": "finish", "arguments": args, "operationId": started["operationId"], "result": control})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	_, cached := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	result, _ := cached["result"].(map[string]any)
	if cached["mode"] != "recovered" || result["outcome"] != "input_changed" {
		t.Fatal("normal refresh became unknown", cached)
	}
	// Once the framework checkpoints the newer input, its frontier is a new
	// intent and does not keep returning the stale cached refresh forever.
	args["_nativeSource"].(map[string]any)["frontierEventId"] = "$new"
	_, next := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if next["mode"] != "execute" {
		t.Fatal(next)
	}
}

func TestNativeCreateRejectsRepeatedRequestAsAmendmentBeforeFencing(t *testing.T) {
	h, store := taskCreateFixture(t)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "default"}
	source := map[string]any{"eventId": "$first", "roomId": "!source:test", "userId": "@human:test", "relatedSources": []string{"$second"}}
	args := map[string]any{"action": "create", "leader": "lead-cr", "title": "Report", "_nativeSource": source}
	w, response := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if w.Code != http.StatusConflict || response["error"] != "repeated_task_request" || response["effect"] != "none" {
		t.Fatalf("expected correctable relation rejection: %d %s", w.Code, w.Body.String())
	}
	keys, err := store.ListObjects(t.Context(), "control/task-native/")
	if err != nil || len(keys) != 0 {
		t.Fatalf("rejected relation fenced a source: %v %v", keys, err)
	}
	delete(source, "relatedSources")
	for _, event := range []string{"$first", "$second"} {
		source["eventId"] = event
		w, response := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
		if w.Code != http.StatusOK || response["mode"] != "execute" {
			t.Fatalf("independent source %s was not admitted: %d %s", event, w.Code, w.Body.String())
		}
	}
}

func TestNativeCreateRouteRejectsUnknownLeaderWithoutFencingCorrectedHandoff(t *testing.T) {
	h, store := taskCreateFixture(t)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "manager"}
	deps := h.coordination.deps
	deps.AuthMw = authpkg.NewMiddleware(&roleAuthenticator{identity: caller}, authpkg.NewCREnricher(deps.Client, "default"), authpkg.NewAuthorizer(), deps.Client, "default")
	srv := NewHTTPServer(":0", deps)
	t.Cleanup(srv.coordinationCancel)
	post := func(leader string) (*httptest.ResponseRecorder, map[string]any) {
		data, _ := json.Marshal(map[string]any{"mode": "begin", "arguments": map[string]any{"action": "create", "leader": leader, "title": "Own request", "_nativeSource": map[string]any{"eventId": "$source", "roomId": "!source:test", "userId": "@human:test"}}})
		r := httptest.NewRequest("POST", "/api/v1/tasks/native-operations", strings.NewReader(string(data)))
		r.Header.Set("Authorization", "Bearer own-manager-token")
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, r)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w, body
	}
	w, rejected := post("not-a-registered-leader")
	if w.Code != 403 || rejected["effect"] != "none" || rejected["error"] != "invalid_task_handoff" {
		t.Fatalf("pre-ledger rejection: %d %s", w.Code, w.Body.String())
	}
	keys, err := store.ListObjects(t.Context(), "control/task-native/")
	if err != nil || len(keys) != 0 {
		t.Fatalf("rejected proposal left a canonical fence: %v %v", keys, err)
	}
	w, corrected := post("lead-cr")
	if w.Code != 200 || corrected["mode"] != "execute" {
		t.Fatalf("corrected registered Leader: %d %s", w.Code, w.Body.String())
	}
	resolved, status, message := h.resolveTaskHandoff(t.Context(), caller, "lead-cr", "$source", "!source:test", "@human:test", "")
	if status != 0 || resolved.RoomID != "!manager-leader:test" || coordinationString(resolved.SourceRoute, "target_session") != "!source:test" || resolved.Recipient != "@lead:test" {
		t.Fatalf("handoff and Human source room must stay distinct: %+v %d %s", resolved, status, message)
	}
}

func TestNativeLeaderAmendIsAdmitted(t *testing.T) {
	h, store, caller := nativeOperationFixture(t)
	putTask(store, "teams/alpha/shared/tasks/exec-one/meta.json", map[string]any{"task_id": "exec-one", "task_kind": "execution", "main_task_id": "main", "team_id": "alpha", "assigned_to": "worker-cr", "status": "in_progress", "spec": "old"})
	args := map[string]any{"action": "amend", "taskId": "exec-one", "spec": "updated requirement", "note": "user clarification"}
	w, result := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if w.Code != 200 || result["mode"] != "execute" {
		t.Fatalf("amend admission: %d %s", w.Code, w.Body.String())
	}
	_, marked := callNativeOperation(h, caller, map[string]any{"mode": "unknown", "arguments": args, "operationId": result["operationId"]})
	if marked["mode"] != "unknown" {
		t.Fatal(marked)
	}
	_, next := callNativeOperation(h, caller, map[string]any{"mode": "admit", "arguments": map[string]any{"action": "get", "taskId": "exec-one"}})
	if next["mode"] != "admitted" || next["operationId"] != nil {
		t.Fatal("Leader could not inspect a node after an uncertain amendment", next)
	}
	_, retry := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if retry["mode"] != "verify" || retry["operationId"] != result["operationId"] {
		t.Fatal("genuine execution amendment lost its verification fence", retry)
	}
}

// The merge that brought origin/main into the feature branch dropped the
// provably-unapplied begin/accept ledger reopening added by 0abe44416: the
// first review_missing accept 409 poisoned the ledger as unknown, after which
// every begin answered mode=verify forever (the live pi-squad4 chain wedged).
// A begin whose authoritative Task is still assigned/planned provably never
// committed, and an uncertain accept on a still-submitted Task provably never
// applied.
func TestNativeUncertainBeginReopensAfterAuthoritativeTaskProvesNoEffect(t *testing.T) {
	h, _, caller := nativeOperationFixture(t)
	args := map[string]any{"action": "begin", "taskId": "main"}
	request := map[string]any{"mode": "begin", "arguments": args}
	w, first := callNativeOperation(h, caller, request)
	if w.Code != 200 || first["mode"] != "execute" {
		t.Fatalf("begin: %d %s", w.Code, w.Body.String())
	}
	if _, marked := callNativeOperation(h, caller, map[string]any{"mode": "unknown", "operationId": first["operationId"], "arguments": args}); marked["mode"] != "unknown" {
		t.Fatal(marked)
	}
	// The authoritative Task is still planned: the uncertain begin never applied.
	if _, pending := callNativeOperation(h, caller, request); pending["mode"] != "execute" || pending["operationId"] == first["operationId"] {
		t.Fatalf("unapplied begin stayed fenced: %v", pending)
	}
}

func TestNativeUncertainBeginResumesCommittedInProgressTask(t *testing.T) {
	h, store, caller := nativeOperationFixture(t)
	args := map[string]any{"action": "begin", "taskId": "main"}
	request := map[string]any{"mode": "begin", "arguments": args}
	_, first := callNativeOperation(h, caller, request)
	_, _ = callNativeOperation(h, caller, map[string]any{"mode": "unknown", "operationId": first["operationId"], "arguments": args})
	key := "teams/alpha/shared/tasks/main/meta.json"
	raw, _ := store.GetObject(t.Context(), key)
	var task map[string]any
	_ = json.Unmarshal(raw, &task)
	task["status"] = "in_progress"
	putTask(store, key, task)
	_, recovered := callNativeOperation(h, caller, request)
	if recovered["mode"] != "recovered" {
		t.Fatalf("committed begin not recovered: %v", recovered)
	}
	result, _ := recovered["result"].(map[string]any)
	taskView, _ := result["task"].(map[string]any)
	if taskView["status"] != "in_progress" {
		t.Fatalf("recovered begin lost the authoritative task: %v", recovered)
	}
}

func TestNativeUncertainAcceptReopensWhileCandidateStillSubmitted(t *testing.T) {
	h, store, caller := nativeOperationFixture(t)
	putTask(store, "teams/alpha/shared/tasks/exec-one/meta.json", map[string]any{"task_id": "exec-one", "task_kind": "execution", "main_task_id": "main", "team_id": "alpha", "assigned_to": "worker-cr", "status": "submitted", "submission_id": "sub-1"})
	args := map[string]any{"action": "accept", "taskId": "exec-one", "submissionId": "sub-1"}
	request := map[string]any{"mode": "begin", "arguments": args}
	_, first := callNativeOperation(h, caller, request)
	if first["mode"] != "execute" {
		t.Fatal(first)
	}
	if _, marked := callNativeOperation(h, caller, map[string]any{"mode": "unknown", "operationId": first["operationId"], "arguments": args}); marked["mode"] != "unknown" {
		t.Fatal(marked)
	}
	_, retried := callNativeOperation(h, caller, request)
	if retried["mode"] != "execute" || retried["operationId"] == first["operationId"] {
		t.Fatalf("unapplied accept stayed fenced: %v", retried)
	}
	// An accept decision can only have applied on the SAME candidate. A completed
	// task carrying a different submission keeps the fence (fail closed).
	if _, marked := callNativeOperation(h, caller, map[string]any{"mode": "unknown", "operationId": retried["operationId"], "arguments": args}); marked["mode"] != "unknown" {
		t.Fatal(marked)
	}
	key := "teams/alpha/shared/tasks/exec-one/meta.json"
	raw, _ := store.GetObject(t.Context(), key)
	var task map[string]any
	_ = json.Unmarshal(raw, &task)
	task["status"], task["submission_id"] = "completed", "sub-9"
	putTask(store, key, task)
	_, fenced := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if fenced["mode"] != "verify" {
		t.Fatalf("decided candidate with a different submission lost its verification fence: %v", fenced)
	}
}

// The symmetric half of the fence reopening: when the authoritative R1 row
// proves the uncertain mutation already committed, the fence must close.
func TestNativeUncertainAcceptClosesFenceWhenServiceDecisionApplied(t *testing.T) {
	h, store, caller := nativeOperationFixture(t)
	key := "teams/alpha/shared/tasks/exec-one/meta.json"
	putTask(store, key, map[string]any{"task_id": "exec-one", "task_kind": "execution", "main_task_id": "main", "team_id": "alpha", "assigned_to": "worker-cr", "status": "submitted", "submission_id": "sub-1"})
	args := map[string]any{"action": "accept", "taskId": "exec-one", "submissionId": "sub-1"}
	request := map[string]any{"mode": "begin", "arguments": args}
	_, begun := callNativeOperation(h, caller, request)
	if begun["mode"] != "execute" {
		t.Fatal(begun)
	}
	_, _ = callNativeOperation(h, caller, map[string]any{"mode": "unknown", "operationId": begun["operationId"], "arguments": args})
	raw, _ := store.GetObject(t.Context(), key)
	var task map[string]any
	_ = json.Unmarshal(raw, &task)
	task["status"], task["submission_id"] = "completed", "sub-1"
	putTask(store, key, task)
	_, admitted := callNativeOperation(h, caller, map[string]any{"mode": "admit", "arguments": map[string]any{"action": "get", "taskId": "exec-one"}})
	if admitted["mode"] != "admitted" {
		t.Fatalf("applied accept kept the verification fence: %v", admitted)
	}
	_, recovered := callNativeOperation(h, caller, request)
	if recovered["mode"] != "recovered" {
		t.Fatalf("applied accept replayed instead of returning its receipt: %v", recovered)
	}
	result, _ := recovered["result"].(map[string]any)
	taskView, _ := result["task"].(map[string]any)
	if taskView["id"] != "exec-one" || taskView["status"] != "completed" {
		t.Fatalf("applied accept receipt = %v", recovered)
	}
}

func TestNativeUncertainSubmitClosesFenceWhenSubmissionCommitted(t *testing.T) {
	h, store, caller := nativeOperationFixture(t)
	key := "teams/alpha/shared/tasks/exec-two/meta.json"
	putTask(store, key, map[string]any{"task_id": "exec-two", "task_kind": "execution", "main_task_id": "main", "team_id": "alpha", "assigned_to": "worker-cr", "status": "in_progress",
		"execution": map[string]any{"generation": 1}})
	args := map[string]any{"action": "submit", "taskId": "exec-two"}
	_, begun := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if begun["mode"] != "execute" {
		t.Fatal(begun)
	}
	_, _ = callNativeOperation(h, caller, map[string]any{"mode": "unknown", "operationId": begun["operationId"], "arguments": args})
	raw, _ := store.GetObject(t.Context(), key)
	var task map[string]any
	_ = json.Unmarshal(raw, &task)
	task["status"], task["submission_id"] = "submitted", "sub-2"
	putTask(store, key, task)
	_, admitted := callNativeOperation(h, caller, map[string]any{"mode": "admit", "arguments": map[string]any{"action": "get", "taskId": "exec-two"}})
	if admitted["mode"] != "admitted" {
		t.Fatalf("applied submit kept the verification fence: %v", admitted)
	}
}

// R1 writes the transition into the service row and does not reconstruct the
// legacy protocol receipts (review.id / completionId residuals). A completed
// authoritative state must still verify the canonical finish, otherwise every
// applied mutation is reported as effect=unknown.
func TestNativeFinishAcceptsServiceTransitionReceipts(t *testing.T) {
	t.Run("accept", func(t *testing.T) {
		h, store, caller := nativeOperationFixture(t)
		key := "teams/alpha/shared/tasks/exec-one/meta.json"
		putTask(store, key, map[string]any{"task_id": "exec-one", "task_kind": "execution", "main_task_id": "main", "team_id": "alpha", "assigned_to": "worker-cr", "status": "submitted", "submission_id": "sub-1"})
		args := map[string]any{"action": "accept", "taskId": "exec-one", "submissionId": "sub-1"}
		_, begun := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
		if begun["mode"] != "execute" {
			t.Fatal(begun)
		}
		raw, _ := store.GetObject(t.Context(), key)
		var task map[string]any
		_ = json.Unmarshal(raw, &task)
		task["status"] = "completed"
		putTask(store, key, task)
		receipt := map[string]any{"id": "exec-one", "status": "completed", "task_kind": "execution", "submission_id": "sub-1"}
		_, verified := callNativeOperation(h, caller, map[string]any{"mode": "finish", "operationId": begun["operationId"], "arguments": args, "result": receipt})
		if verified["mode"] != "verified" {
			t.Fatalf("service accept receipt not verified: %v", verified)
		}
	})
	t.Run("submit", func(t *testing.T) {
		h, store, caller := nativeOperationFixture(t)
		key := "teams/alpha/shared/tasks/exec-two/meta.json"
		putTask(store, key, map[string]any{"task_id": "exec-two", "task_kind": "execution", "main_task_id": "main", "team_id": "alpha", "assigned_to": "worker-cr", "status": "in_progress",
			"execution": map[string]any{"generation": 1}})
		args := map[string]any{"action": "submit", "taskId": "exec-two"}
		_, begun := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
		if begun["mode"] != "execute" {
			t.Fatal(begun)
		}
		raw, _ := store.GetObject(t.Context(), key)
		var task map[string]any
		_ = json.Unmarshal(raw, &task)
		task["status"], task["submission_id"] = "submitted", "sub-2"
		putTask(store, key, task)
		receipt := map[string]any{"id": "exec-two", "status": "submitted", "task_kind": "execution", "submission_id": "sub-2"}
		_, verified := callNativeOperation(h, caller, map[string]any{"mode": "finish", "operationId": begun["operationId"], "arguments": args, "result": receipt})
		if verified["mode"] != "verified" {
			t.Fatalf("service submit receipt not verified: %v", verified)
		}
	})
	t.Run("complete", func(t *testing.T) {
		h, store, caller := nativeOperationFixture(t)
		key := "teams/alpha/shared/tasks/main/meta.json"
		args := map[string]any{"action": "complete", "taskId": "main", "report": "final report"}
		_, begun := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
		if begun["mode"] != "execute" {
			t.Fatal(begun)
		}
		raw, _ := store.GetObject(t.Context(), key)
		var task map[string]any
		_ = json.Unmarshal(raw, &task)
		task["status"] = "completed"
		putTask(store, key, task)
		receipt := map[string]any{"id": "main", "status": "completed", "task_kind": "main"}
		_, verified := callNativeOperation(h, caller, map[string]any{"mode": "finish", "operationId": begun["operationId"], "arguments": args, "result": receipt})
		if verified["mode"] != "verified" {
			t.Fatalf("service completion receipt not verified: %v", verified)
		}
	})
	t.Run("accept_envelope", func(t *testing.T) {
		h, store, caller := nativeOperationFixture(t)
		key := "teams/alpha/shared/tasks/exec-one/meta.json"
		putTask(store, key, map[string]any{"task_id": "exec-one", "task_kind": "execution", "main_task_id": "main", "team_id": "alpha", "assigned_to": "worker-cr", "status": "submitted", "submission_id": "sub-1"})
		args := map[string]any{"action": "accept", "taskId": "exec-one", "submissionId": "sub-1"}
		_, begun := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
		if begun["mode"] != "execute" {
			t.Fatal(begun)
		}
		raw, _ := store.GetObject(t.Context(), key)
		var task map[string]any
		_ = json.Unmarshal(raw, &task)
		task["status"] = "completed"
		putTask(store, key, task)
		// The exact legacy envelope the R1 gateway returns for an accept.
		receipt := map[string]any{
			"task":           map[string]any{"id": "exec-one", "status": "completed", "kind": "execution", "submissionId": "sub-1"},
			"review":         map[string]any{"id": "service-accept:sub-1", "submissionId": "sub-1", "accepted": true, "status": "completed"},
			"mainProjection": "pending",
		}
		_, verified := callNativeOperation(h, caller, map[string]any{"mode": "finish", "operationId": begun["operationId"], "arguments": args, "result": receipt})
		if verified["mode"] != "verified" {
			t.Fatalf("synthesized service accept receipt not verified: %v", verified)
		}
	})
	t.Run("reject_envelope", func(t *testing.T) {
		h, store, caller := nativeOperationFixture(t)
		key := "teams/alpha/shared/tasks/exec-one/meta.json"
		putTask(store, key, map[string]any{"task_id": "exec-one", "task_kind": "execution", "main_task_id": "main", "team_id": "alpha", "assigned_to": "worker-cr", "status": "submitted", "submission_id": "sub-1"})
		args := map[string]any{"action": "reject", "taskId": "exec-one", "submissionId": "sub-1"}
		_, begun := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
		if begun["mode"] != "execute" {
			t.Fatal(begun)
		}
		raw, _ := store.GetObject(t.Context(), key)
		var task map[string]any
		_ = json.Unmarshal(raw, &task)
		task["status"] = "revision"
		putTask(store, key, task)
		receipt := map[string]any{
			"task":           map[string]any{"id": "exec-one", "status": "revision", "kind": "execution", "submissionId": "sub-1"},
			"review":         map[string]any{"id": "service-reject:sub-1", "submissionId": "sub-1", "accepted": false, "status": "revision"},
			"mainProjection": "pending",
		}
		_, verified := callNativeOperation(h, caller, map[string]any{"mode": "finish", "operationId": begun["operationId"], "arguments": args, "result": receipt})
		if verified["mode"] != "verified" {
			t.Fatalf("synthesized service reject receipt not verified: %v", verified)
		}
	})
	t.Run("envelope_candidate_mismatch_fails_closed", func(t *testing.T) {
		h, store, caller := nativeOperationFixture(t)
		key := "teams/alpha/shared/tasks/exec-one/meta.json"
		putTask(store, key, map[string]any{"task_id": "exec-one", "task_kind": "execution", "main_task_id": "main", "team_id": "alpha", "assigned_to": "worker-cr", "status": "submitted", "submission_id": "sub-1"})
		args := map[string]any{"action": "accept", "taskId": "exec-one", "submissionId": "sub-1"}
		_, begun := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
		raw, _ := store.GetObject(t.Context(), key)
		var task map[string]any
		_ = json.Unmarshal(raw, &task)
		task["status"], task["submission_id"] = "completed", "sub-9"
		putTask(store, key, task)
		receipt := map[string]any{
			"task":           map[string]any{"id": "exec-one", "status": "completed", "submissionId": "sub-1"},
			"review":         map[string]any{"id": "service-accept:sub-1", "submissionId": "sub-1", "accepted": true, "status": "completed"},
			"mainProjection": "pending",
		}
		w, rejected := callNativeOperation(h, caller, map[string]any{"mode": "finish", "operationId": begun["operationId"], "arguments": args, "result": receipt})
		if w.Code == http.StatusOK || rejected["mode"] == "verified" {
			t.Fatalf("mismatched envelope candidate verified: %d %s", w.Code, w.Body.String())
		}
	})
	t.Run("mismatched_decision_fails_closed", func(t *testing.T) {
		h, store, caller := nativeOperationFixture(t)
		key := "teams/alpha/shared/tasks/exec-one/meta.json"
		putTask(store, key, map[string]any{"task_id": "exec-one", "task_kind": "execution", "main_task_id": "main", "team_id": "alpha", "assigned_to": "worker-cr", "status": "submitted", "submission_id": "sub-1"})
		args := map[string]any{"action": "accept", "taskId": "exec-one", "submissionId": "sub-1"}
		_, begun := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
		raw, _ := store.GetObject(t.Context(), key)
		var task map[string]any
		_ = json.Unmarshal(raw, &task)
		task["status"], task["submission_id"] = "completed", "sub-9"
		putTask(store, key, task)
		receipt := map[string]any{"id": "exec-one", "status": "completed", "submission_id": "sub-1"}
		w, rejected := callNativeOperation(h, caller, map[string]any{"mode": "finish", "operationId": begun["operationId"], "arguments": args, "result": receipt})
		if w.Code == http.StatusOK || rejected["mode"] == "verified" {
			t.Fatalf("mismatched candidate verified: %d %s", w.Code, w.Body.String())
		}
	})
}
func TestRecoveredWorkerCanReportBlockedAfterUnknownSubmission(t *testing.T) {
	for _, tc := range []struct {
		name, status, action, result, want string
		ended                              bool
	}{
		{"blocked report", "in_progress", "submit", "BLOCKED", "execute", true},
		{"succeeded report", "in_progress", "submit", "SUCCESS", "verify", true},
		{"new execution", "in_progress", "begin", "", "verify", true},
		{"prior call still running", "in_progress", "submit", "BLOCKED", "verify", false},
		{"already submitted", "submitted", "submit", "BLOCKED", "verify", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, store, caller := nativeOperationFixture(t)
			h.recovery = NewTaskRecoveryHandler(h, ServerDeps{})
			h.recovery.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
				return "native-instance", "openclaw", nil
			}
			const key = "teams/alpha/shared/tasks/execution/meta.json"
			record := map[string]any{
				"task_id": "execution", "task_kind": "execution", "status": "in_progress",
				"assigned_to": caller.Username, "notifyTxn": "same-assignment",
				"execution": map[string]any{"generation": uint64(1)},
			}
			putTask(store, key, record)
			input := map[string]any{"action": "submit", "taskId": "execution", "status": "SUCCESS", "summary": "prior result"}
			_, begun := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": input})
			if begun["mode"] != "execute" {
				t.Fatal(begun)
			}
			if tc.ended {
				_, saved := callNativeOperation(h, caller, map[string]any{
					"mode": "unknown", "operationId": begun["operationId"], "arguments": input,
				})
				if saved["mode"] != "unknown" {
					t.Fatal(saved)
				}
			}
			record["status"] = tc.status
			record["execution"] = map[string]any{"generation": uint64(2), "process_id": "canonical-process",
				"instance_id": "native-instance", "state": "needs_verification"}
			if tc.status == "submitted" {
				record["submission_id"] = "another-submission"
			}
			putTask(store, key, record)
			input = map[string]any{"action": tc.action, "taskId": "execution"}
			if tc.action == "submit" {
				input["status"], input["summary"] = tc.result, "prior tool needs verification"
			}
			w, next := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": input})
			if w.Code != 200 || next["mode"] != tc.want {
				t.Fatalf("recovered decision: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestNativeForceFinishIndependentOfUncertainMainOperation(t *testing.T) {
	for _, action := range []string{"plan", "amend", "complete", "cancel"} {
		t.Run(action, func(t *testing.T) {
			h, _, caller := nativeOperationFixture(t)
			args := map[string]any{"action": action, "taskId": "main"}
			if action == "amend" {
				args["replacementNodes"] = planRequest().Nodes
			}
			w, original := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
			if original["mode"] != "execute" {
				t.Fatal(w.Body.String())
			}
			_, admitted := callNativeOperation(h, caller, map[string]any{"mode": "admit", "arguments": map[string]any{"action": "get", "taskId": "main"}})
			if admitted["mode"] != "admitted" {
				t.Fatal("Leader cannot inspect task", admitted)
			}
			force := map[string]any{"action": "force_finish", "taskId": "main", "report": "Available findings", "reason": "Worker unavailable, C unfinished, report missing"}
			w, begun := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": force})
			if begun["mode"] != "execute" {
				t.Fatal(w.Body.String())
			}
			w = callForceFinish(h, caller)
			var receipt map[string]any
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil {
				t.Fatal(w.Body.String())
			}
			_, retry := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": force})
			if retry["mode"] != "execute" || retry["operationId"] != begun["operationId"] {
				t.Fatal("lost response", retry)
			}
			w, done := callNativeOperation(h, caller, map[string]any{"mode": "finish", "arguments": force, "operationId": begun["operationId"], "result": receipt})
			if done["mode"] != "verified" {
				t.Fatal(w.Body.String())
			}
			_, prior := callNativeOperation(h, caller, map[string]any{"mode": "unknown", "arguments": args, "operationId": original["operationId"]})
			if prior["mode"] != "unknown" {
				t.Fatal("prior ledger overwritten", prior)
			}
		})
	}
}

func TestNativeForceFinishCanCorrectMissingArtifactBeforeCommit(t *testing.T) {
	h, _, caller := nativeOperationFixture(t)
	args := map[string]any{"action": "force_finish", "taskId": "main", "report": "Available findings", "reason": "Missing report", "artifacts": []string{"bad-id"}}
	_, start := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if w := callForceFinish(h, caller, "bad-id"); w.Code != 404 {
		t.Fatal(w.Body.String())
	}
	_, _ = callNativeOperation(h, caller, map[string]any{"mode": "unknown", "arguments": args, "operationId": start["operationId"]})
	delete(args, "artifacts")
	_, retry := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
	if retry["mode"] != "execute" {
		t.Fatal(retry)
	}
}

func TestOptionalIntermediateCannotFenceSubmission(t *testing.T) {
	for _, state := range []string{"not-sent", "started", "unknown"} {
		t.Run(state, func(t *testing.T) {
			h, store, caller := nativeOperationFixture(t)
			putTask(store, "teams/alpha/shared/tasks/execution/meta.json", map[string]any{
				"task_id": "execution", "task_kind": "execution", "status": "in_progress",
				"assigned_to": caller.Username, "notifyTxn": "assignment", "execution": map[string]any{"generation": 1},
			})
			if state != "not-sent" {
				args := map[string]any{"action": "files_put", "taskId": "execution", "kind": "intermediate", "source": "draft.txt", "name": "draft.txt", "optional": true}
				start := map[string]any{"mode": "begin", "arguments": args, "optionalIntermediate": true}
				_, begun := callNativeOperation(h, caller, start)
				if begun["mode"] != "execute" {
					t.Fatal(begun)
				}
				if state == "unknown" {
					_, lost := callNativeOperation(h, caller, map[string]any{"mode": "unknown", "arguments": args, "optionalIntermediate": true, "operationId": begun["operationId"]})
					if lost["mode"] != "unknown" {
						t.Fatal(lost)
					}
				}
				// A duplicate optional write still cannot be replayed.
				if _, again := callNativeOperation(h, caller, start); again["mode"] != "verify" {
					t.Fatal(again)
				}
			}
			_, admission := callNativeOperation(h, caller, map[string]any{"mode": "admit", "arguments": map[string]any{"action": "get", "taskId": "execution"}})
			if admission["mode"] != "admitted" {
				t.Fatal(admission)
			}
			submit := map[string]any{"mode": "begin", "arguments": map[string]any{"action": "submit", "taskId": "execution", "summary": "done", "files": []string{"result.txt"}}}
			if _, first := callNativeOperation(h, caller, submit); first["mode"] != "execute" {
				t.Fatal(first)
			}
			// A flag on a final operation cannot escape the original submission fence.
			submit["optionalIntermediate"] = true
			if _, again := callNativeOperation(h, caller, submit); again["mode"] != "verify" {
				t.Fatal(again)
			}
		})
	}
}

func TestResumeAfterUnpublishedTaskProbe(t *testing.T) {
	for _, tc := range []struct {
		name         string
		generation   uint64
		amended      bool
		barrier      string
		action, want string
	}{
		{"new generation and amended", 2, true, "", "begin", "execute"},
		{"unamended", 2, false, "", "begin", "verify"},
		{"file index exists", 2, true, "task_files", "begin", "verify"},
		{"submission exists", 2, true, "task_submission", "begin", "verify"},
		{"unresolved operation", 2, true, "checkpoint", "begin", "verify"},
		{"same generation", 1, true, "", "begin", "verify"},
		{"no implicit retry", 2, true, "", "files_put", "verify"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, store, caller := nativeOperationFixture(t)
			h.recovery.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
				return "native-instance", "openclaw", nil
			}
			const key = "teams/alpha/shared/tasks/execution/meta.json"
			record := map[string]any{"task_id": "execution", "task_kind": "execution", "status": "in_progress", "assigned_to": caller.Username, "notifyTxn": "assignment", "execution": map[string]any{"generation": 1}}
			putTask(store, key, record)
			args := map[string]any{"action": "files_put", "taskId": "execution", "name": "probe.bin", "source": "probe.bin"}
			_, begun := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": args})
			_, prior := callNativeOperation(h, caller, map[string]any{"mode": "unknown", "arguments": args, "operationId": begun["operationId"]})
			if prior["mode"] != "unknown" {
				t.Fatal(prior)
			}
			record["execution"] = map[string]any{"generation": tc.generation, "process_id": "canonical-process", "instance_id": "native-instance", "state": "active"}
			if tc.amended {
				record["amend_notification"] = "amended-123"
			}
			if tc.barrier == "checkpoint" {
				record["execution"].(map[string]any)["checkpoint"] = taskCheckpoint{Operation: &taskOperation{State: "unknown"}}
			} else if tc.barrier != "" {
				record[tc.barrier] = map[string]any{}
			}
			putTask(store, key, record)
			w, result := callNativeOperation(h, caller, map[string]any{"mode": "begin", "arguments": map[string]any{"action": tc.action, "taskId": "execution"}})
			if result["mode"] != tc.want {
				t.Fatal(w.Code, w.Body.String())
			}
		})
	}
}
