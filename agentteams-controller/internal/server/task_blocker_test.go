package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func TestLeaderBlockerReview(t *testing.T) {
	for _, mode := range []string{"verification", "interrupted"} {
		t.Run(mode, func(t *testing.T) {
			h, store, id := newExecutionRetryFixture(t)
			child := retryRecord(t, h, id)
			run := taskExecution{Generation: 1, State: "active", InstanceID: "instance-1", ProcessID: "process-1"}
			op := &taskOperation{ID: "tools:1", State: "unknown", Evidence: "private"}
			if mode == "verification" {
				run.State = "needs_verification"
				run.Checkpoint = &taskCheckpoint{Operation: op}
				if blockerReviewToken(child, run) != "" {
					t.Fatal("live tool eligible")
				}
				run.Verification = &taskVerification{Operation: op.ID, Assignee: child["assigned_to"].(string), Attempts: 1}
			} else {
				run.Interrupted = op
			}
			child["execution"] = run
			putTask(store, retryKey(id), child)
			view := executionRecoveryContext(child, run)
			if view.ReviewToken == "" {
				t.Fatal("missing review token")
			}
			body := strings.Replace(retryExecutionBody, "{", `{"reviewToken":"`+view.ReviewToken+`",`, 1)
			mux := retryIdentityMux(t, h, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"})
			if w := postExecutionRetry(mux, id, retryExecutionBody); w.Code != 409 {
				t.Fatal("unsafe replay", w.Code)
			}
			if w := postExecutionRetry(mux, id, strings.Replace(body, view.ReviewToken, "stale", 1)); w.Code != 409 {
				t.Fatal("stale review", w.Code)
			}
			if w := postExecutionRetry(mux, id, body); w.Code != 200 || strings.Contains(w.Body.String(), "private") {
				t.Fatal(w.Code, w.Body.String())
			}
			checkBlocker(t, h, id)
			if w := postExecutionRetry(mux, id, body); w.Code != 409 {
				t.Fatal("duplicate review", w.Code)
			}
			verifyContinuation(t, h, id)
		})
	}
}

func checkBlocker(t *testing.T, h *ProjectHandler, id string) {
	child := retryRecord(t, h, id)
	notice := coordinationMap(coordinationMap(child, "task_notifications"), "submitted")
	if child["result_status"] != "BLOCKED" || child["status"] != "submitted" || notice["recipient"] != "lead-cr" || child["task_revision"] != nil {
		t.Fatalf("missing Leader review: %+v", child)
	}
}

func TestEmptyTurnsAcrossReclaimsStopAtReview(t *testing.T) {
	h, store, id := newExecutionRetryFixture(t)
	call := func(action string, cp *taskCheckpoint, want int) {
		body, _ := store.GetObject(t.Context(), retryKey(id))
		data, _ := json.Marshal(map[string]any{"action": action, "instance_id": "instance-1", "process_id": "process-1", "checkpoint": cp})
		req := httptest.NewRequest("POST", "/execution?team=alpha", strings.NewReader(string(data)))
		req.SetPathValue("id", id)
		req.Header.Set("If-Match", contentETag(body))
		w := httptest.NewRecorder()
		h.recovery.UpdateExecution(w, withCaller(req, &authpkg.CallerIdentity{Username: "worker-cr", Role: authpkg.RoleWorker, Team: "alpha"}))
		if w.Code != want {
			t.Fatalf("%s: %d %s", action, w.Code, w.Body.String())
		}
	}
	for i := 1; i <= failureLimit; i++ {
		call("release", &taskCheckpoint{Version: uint64(i)}, 200)
		if i < failureLimit {
			call("claim", nil, 200)
		}
	}
	checkBlocker(t, h, id)
	call("claim", nil, 409)
	verifyContinuation(t, h, id)
	run := taskExecution{Guard: &executionGuard{EmptyTurns: failureLimit - 1}}
	if run.observeTurn(&taskCheckpoint{CompletedSteps: []string{"new progress"}}, true) || run.Guard.EmptyTurns != 0 {
		t.Fatal("progress did not reset release counter")
	}
}

func TestPreparationFailureBeforeBegin(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	child := retryRecord(t, h, id)
	child["execution"] = taskExecution{Generation: 1, State: "active", InstanceID: "instance-1", ProcessID: "process-1"}
	putTask(store, retryKey(id), child)
	body, _ := store.GetObject(t.Context(), retryKey(id))
	for _, process := range []string{"wrong", "process-1", "process-1", "process-1"} {
		input, _ := json.Marshal(map[string]string{"action": "preparation_failed", "instance_id": "instance-1", "process_id": process})
		req := httptest.NewRequest("POST", "/execution?team=alpha", strings.NewReader(string(input)))
		req.SetPathValue("id", id)
		req.Header.Set("If-Match", contentETag(body))
		w := httptest.NewRecorder()
		h.recovery.UpdateExecution(w, withCaller(req, &authpkg.CallerIdentity{Username: "worker-cr", Role: authpkg.RoleWorker, Team: "alpha"}))
		if process == "wrong" && w.Code != 409 || process == "process-1" && w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		body, _ = store.GetObject(t.Context(), retryKey(id))
	}
	checkBlocker(t, h, id)
	verifyContinuation(t, h, id)
}
