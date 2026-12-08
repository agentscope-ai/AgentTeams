package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// callReceiptRoute drives the R1 gateway receipt adapter with one canned
// service response and (for complete) the transition request body.
func callReceiptRoute(t *testing.T, project *ProjectHandler, action string, status int, body, requestBody string, caller *authpkg.CallerIdentity) (int, map[string]any, string) {
	t.Helper()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	var request *http.Request
	if requestBody == "" {
		request = httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/"+action, nil)
	} else {
		request = httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/"+action, strings.NewReader(requestBody))
	}
	if caller != nil {
		request = withCaller(request, caller)
	}
	recorder := httptest.NewRecorder()
	canonicalReceiptRoute(inner, project, action).ServeHTTP(recorder, request)
	var parsed map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &parsed)
	return recorder.Code, parsed, recorder.Body.String()
}

func receiptTask(t *testing.T, envelope map[string]any) (map[string]any, string) {
	t.Helper()
	task, _ := envelope["task"].(map[string]any)
	if task == nil {
		t.Fatalf("receipt envelope lost its task: %v", envelope)
	}
	return task, notificationString(task, "status")
}

// The canonical Harness confirms a decision only when the legacy envelope
// carries task{id,status,submissionId}, review{submissionId,accepted,status,id}
// and a projection value (task_canonical.review_receipt).
func TestServiceReceiptAdaptsAcceptAndRejectForCanonicalConfirmation(t *testing.T) {
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	for _, tc := range []struct {
		action     string
		taskStatus string
		accepted   bool
	}{
		{"accept", "completed", true},
		{"reject", "revision", false},
	} {
		t.Run(tc.action, func(t *testing.T) {
			body := `{"id":"exec-one","status":"` + tc.taskStatus + `","task_kind":"execution","submission_id":"sub-1"}`
			code, envelope, raw := callReceiptRoute(t, nil, tc.action, http.StatusOK, body, "", caller)
			if code != http.StatusOK {
				t.Fatalf("status = %d %s", code, raw)
			}
			task, status := receiptTask(t, envelope)
			review, _ := envelope["review"].(map[string]any)
			if task["id"] != "exec-one" || status != tc.taskStatus || task["submissionId"] != "sub-1" {
				t.Fatalf("task receipt = %v", task)
			}
			if review == nil || review["submissionId"] != "sub-1" || review["accepted"] != tc.accepted || review["status"] != tc.taskStatus || !strings.HasPrefix(notificationString(review, "id"), "service-"+tc.action+":") {
				t.Fatalf("review receipt = %v", review)
			}
			if projection, _ := envelope["mainProjection"].(string); projection != "pending" && projection != "applied" {
				t.Fatalf("projection = %v", envelope["mainProjection"])
			}
		})
	}
}

func TestServiceReceiptAdaptsSubmittedCandidate(t *testing.T) {
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "worker-cr", Team: "alpha"}
	body := `{"id":"exec-two","status":"submitted","task_kind":"execution","submission_id":"sub-2"}`
	code, envelope, raw := callReceiptRoute(t, nil, "submit", http.StatusOK, body, "", caller)
	if code != http.StatusOK {
		t.Fatalf("status = %d %s", code, raw)
	}
	task, status := receiptTask(t, envelope)
	notification, _ := envelope["notification"].(map[string]any)
	if task["id"] != "exec-two" || status != "submitted" || task["submissionId"] != "sub-2" {
		t.Fatalf("task receipt = %v", task)
	}
	if notification == nil || notification["status"] != "pending" {
		t.Fatalf("notification receipt = %v", notification)
	}
}

// The adapter must never turn an error or an unprovable view into a receipt:
// the client keeps its verification fence (fail-closed semantics unchanged).
func TestServiceReceiptFailsClosed(t *testing.T) {
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	for _, tc := range []struct {
		name   string
		action string
		status int
		body   string
	}{
		{"error status", "accept", http.StatusConflict, `{"error":{"code":"review_missing"}}`},
		{"accept without submission", "accept", http.StatusOK, `{"id":"exec-one","status":"completed"}`},
		{"submit without submission", "submit", http.StatusOK, `{"id":"exec-one","status":"submitted"}`},
		{"submit handoff variant", "submit", http.StatusOK, `{"id":"exec-one","status":"completed","submission_id":"sub-1"}`},
		{"unknown action", "cancel", http.StatusOK, `{"id":"exec-one","status":"cancelled"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, raw := callReceiptRoute(t, nil, tc.action, tc.status, tc.body, "", caller)
			if code != tc.status || raw != tc.body {
				t.Fatalf("fail-closed passthrough changed: %d %q", code, raw)
			}
		})
	}
}

// A completion verifies only after the direct-to-service complete path persists
// the leader's final report where the coordination resolver reads it
// (planPath result.md) and restores the main_task_completed notification intent
// the R1 route skips. Without a report the adapter stays fail-closed.
func TestServiceReceiptCompletionPersistsFinalReportAndClosure(t *testing.T) {
	h, store, caller, _ := taskPlanFixture(t)
	putTask(store, "teams/alpha/shared/tasks/main/meta.json", map[string]any{
		"task_id": "main", "task_kind": "main", "team_id": "alpha", "status": "completed", "room_id": "!task:test",
	})
	report := "最终交付：fib 实现通过 QA 独立复跑验证。"
	requestBody := `{"report":"` + report + `"}`
	body := `{"id":"main","status":"completed","task_kind":"main","team_id":"alpha"}`
	code, envelope, raw := callReceiptRoute(t, h, "complete", http.StatusOK, body, requestBody, caller)
	if code != http.StatusOK {
		t.Fatalf("status = %d %s", code, raw)
	}
	task, status := receiptTask(t, envelope)
	if status != "completed" || task["completionId"] != serviceCompletionID("main") {
		t.Fatalf("completion receipt = %v", envelope)
	}
	notification, _ := envelope["notification"].(map[string]any)
	if notification == nil || (notification["status"] != "pending" && notification["status"] != "queued") {
		t.Fatalf("completion notification = %v", notification)
	}
	// The coordination resolver reads exactly this path for main_task_completed.
	planPath := coordinationPlanPath(coordinationEvent{MainTaskID: "main", StorageTeam: "alpha"}, "result.md")
	saved, err := h.taskState.ReadBlob(t.Context(), planPath)
	if err != nil || string(saved) != report {
		t.Fatalf("final report not persisted for the resolver: err=%v body=%q", err, saved)
	}
	projected, _, err := h.taskState.ReadTask(t.Context(), "teams/alpha/shared/tasks/main/meta.json")
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	_ = json.Unmarshal(projected, &document)
	intents := coordinationMap(document, "task_notifications")
	completed := coordinationMap(intents, "completed")
	if completed == nil || coordinationString(coordinationMap(completed, "event"), "kind") != "main_task_completed" {
		t.Fatalf("completion closure intent missing: %v", intents)
	}
}

func TestServiceReceiptCompletionWithoutReportFailsClosed(t *testing.T) {
	h, store, caller, _ := taskPlanFixture(t)
	putTask(store, "teams/alpha/shared/tasks/main/meta.json", map[string]any{
		"task_id": "main", "task_kind": "main", "team_id": "alpha", "status": "completed",
	})
	body := `{"id":"main","status":"completed","task_kind":"main","team_id":"alpha"}`
	for _, requestBody := range []string{"", `{}`, `{"report":"   "}`} {
		code, _, raw := callReceiptRoute(t, h, "complete", http.StatusOK, body, requestBody, caller)
		if code != http.StatusOK || raw != body {
			t.Fatalf("completion without a report did not fail closed: %d %q", code, raw)
		}
	}
}

func TestServiceReceiptCompletionWithoutProjectionFailsClosed(t *testing.T) {
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	body := `{"id":"main","status":"completed","task_kind":"main","team_id":"alpha"}`
	code, _, raw := callReceiptRoute(t, nil, "complete", http.StatusOK, body, `{"report":"final"}`, caller)
	if code != http.StatusOK || raw != body {
		t.Fatalf("unprojected completion did not fail closed: %d %q", code, raw)
	}
}
