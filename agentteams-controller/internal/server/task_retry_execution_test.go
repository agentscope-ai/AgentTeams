package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const retryExecutionBody = `{"mainTaskId":"main","generation":1,"reason":"test run stalled"}`

func retryExecutionMux(t *testing.T, h *ProjectHandler, role string) http.Handler {
	t.Helper()
	return retryIdentityMux(t, h, &authpkg.CallerIdentity{Username: "operator", Role: role, Team: "alpha"})
}

func retryIdentityMux(t *testing.T, h *ProjectHandler, caller *authpkg.CallerIdentity) http.Handler {
	t.Helper()
	deps := h.coordination.deps
	deps.OSS = h.oss
	deps.AuthMw = authpkg.NewMiddleware(&roleAuthenticator{identity: caller}, nil, authpkg.NewAuthorizer(), deps.Client, "default")
	srv := NewHTTPServer(":0", deps)
	t.Cleanup(srv.coordinationCancel)
	return srv.Mux
}

func postExecutionRetry(mux http.Handler, id, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/v1/tasks/"+id+"/retry-execution?team=alpha", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer test")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func retryKey(id string) string { return "teams/alpha/shared/tasks/" + id + "/meta.json" }
func retryRecord(t *testing.T, h *ProjectHandler, id string) map[string]any {
	t.Helper()
	task, err := h.coordination.read(t.Context(), retryKey(id))
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func retryClaim(t *testing.T, h *ProjectHandler, store *ossfake.Memory, id string) {
	t.Helper()
	child := retryRecord(t, h, id)
	child["execution"] = map[string]any{"generation": 1, "instance_id": "instance-1", "process_id": "process-1", "state": "active"}
	putTask(store, retryKey(id), child)
	req := httptest.NewRequest("POST", "/begin?team=alpha", nil)
	req.SetPathValue("id", id)
	req.Header.Set("X-AgentTeams-Process-ID", "process-1")
	w := httptest.NewRecorder()
	h.BeginTask(w, withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: child["assigned_to"].(string), Team: "alpha"}))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestRetryExecutionTopology(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	plan := taskPlanRequest{Overview: "Validate build", Nodes: []taskPlanNode{
		{ID: "analysis", AssignedTo: "worker-cr", Spec: "Assess", DependsOn: []string{}},
		{ID: "development", AssignedTo: "worker-cr", Spec: "Implement", DependsOn: []string{"analysis"}},
		{ID: "test_design", AssignedTo: "second-cr", Spec: "Design", DependsOn: []string{"analysis"}},
		{ID: "testing", AssignedTo: "second-cr", Spec: "Check build", DependsOn: []string{"development", "test_design"}},
		{ID: "review", AssignedTo: "worker-cr", Spec: "Review build", DependsOn: []string{"testing"}},
	}}
	if w := callPlan(h, leader, plan); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	id := func(step string) string { return taskPlanExecutionID("alpha", "main", step) }
	saved := map[string]string{}
	for _, node := range plan.Nodes[:3] {
		key := id(node.ID)
		saved[key] = submitPlannedCandidate(t, h, store, key, node.AssignedTo, node.Spec)
		if retryRecord(t, h, key)["status"] == "submitted" {
			acceptPlannedCandidate(t, h, leader, key, saved[key])
		}
	}
	old := id("testing")
	retryClaim(t, h, store, old)
	before := retryRecord(t, h, old)
	body := strings.Replace(retryExecutionBody, "{", `{"instructions":"resume from verified inputs",`, 1)
	if w := postExecutionRetry(retryExecutionMux(t, h, authpkg.RoleAdmin), old, body); w.Code != 403 {
		t.Fatal("operator changed requirements", w.Code)
	}
	mux := retryIdentityMux(t, h, leader)
	var replacement string
	for i := 0; i < 2; i++ {
		w := postExecutionRetry(mux, old, body)
		var result struct{ ReplacementTaskID, DispatchStatus string }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ReplacementTaskID == "" || result.DispatchStatus != "ready" {
			t.Fatalf("attempt %d: %d %s", i, w.Code, w.Body.String())
		}
		if i > 0 && replacement != result.ReplacementTaskID {
			t.Fatal("retry created another replacement")
		}
		replacement = result.ReplacementTaskID
	}
	retired := retryRecord(t, h, old)
	fresh := retryRecord(t, h, replacement)
	if retired["status"] != "revision" || retired["task_submission"] != nil || fresh["assigned_to"] != before["assigned_to"] || fresh["status"] != "assigned" || fresh["notifyTxn"] == before["notifyTxn"] || !strings.HasPrefix(coordinationString(fresh, "spec"), coordinationString(before, "spec")) || !strings.HasSuffix(coordinationString(fresh, "spec"), "resume from verified inputs") || strings.Contains(coordinationString(fresh, "spec"), "test run stalled") || fresh["execution"] != nil {
		t.Fatalf("retired=%v fresh=%v", retired["status"], fresh["status"])
	}
	main := retryRecord(t, h, "main")
	if coordinationMap(coordinationMap(main, "task_plan"), "pending_reviews")[old] != nil {
		t.Fatal("an operator retry must not queue a Leader review")
	}
	if len(main["tasks"].([]any)) != 5 || len(coordinationMap(main, "task_attempts")) != 1 {
		t.Fatal("wrong plan size")
	}
	for k, v := range saved {
		if retryRecord(t, h, k)["submission_id"] != v {
			t.Fatal("changed accepted input", k)
		}
	}
	for _, raw := range main["tasks"].([]any) {
		node := raw.(map[string]any)
		if node["task_id"] == id("review") && (node["status"] != "planned" || node["depends_on"].([]any)[0] != replacement) {
			t.Fatal("consumer not rewired")
		}
	}
	r := httptest.NewRequest("POST", "/submit?team=alpha", strings.NewReader(`{"status":"SUCCESS","summary":"late","report":"old result"}`))
	r.Header.Set("X-AgentTeams-Process-ID", "process-1")
	r.SetPathValue("id", old)
	w := httptest.NewRecorder()
	h.SubmitTask(w, withCaller(r, &authpkg.CallerIdentity{Username: "second-cr", Role: authpkg.RoleWorker, Team: "alpha"}))
	if w.Code != 409 || retryRecord(t, h, old)["status"] != "revision" {
		t.Fatal(w.Code, w.Body.String())
	}
	sub := submitPlannedCandidate(t, h, store, replacement, "second-cr", "verified build")
	if retryRecord(t, h, replacement)["status"] == "submitted" {
		acceptPlannedCandidate(t, h, leader, replacement, sub)
	}
	consumer := retryRecord(t, h, id("review"))
	inputs, _, err := h.taskBeginInputs(httptest.NewRequest("GET", "/inputs", nil), retryKey(id("review")), consumer, nil)
	if err != nil || len(inputs) != 1 || inputs[0].TaskID != replacement || inputs[0].SubmissionID != sub {
		t.Fatalf("wrong downstream input: %+v %v", inputs, err)
	}
	if consumer["status"] != "assigned" {
		t.Fatal("review did not start after retry")
	}
	reviewID := id("review")
	final := submitPlannedCandidate(t, h, store, reviewID, "worker-cr", "accepted downstream evidence")
	if retryRecord(t, h, reviewID)["status"] == "submitted" {
		acceptPlannedCandidate(t, h, leader, reviewID, final)
	}
	if w := callTaskCompleteWithOutputs(t, h, leader, "Verified after recovery"); w.Code != 200 {
		t.Fatalf("close: %d %s", w.Code, w.Body.String())
	}
	if retryRecord(t, h, "main")["status"] != "completed" {
		t.Fatal("main task did not close")
	}
}

func newExecutionRetryFixture(t *testing.T) (*ProjectHandler, *ossfake.Memory, string) {
	t.Helper()
	h, store, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	retryClaim(t, h, store, id)
	return h, store, id
}

func TestRetryExecutionGuards(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{
		{"worker", 403},
		{"manager", 403},
		{"leader", 403},
		{"wrong team", 404},
		{"override assignee", 400},
		{"missing reason", 400},
		{"different main", 409},
		{"generation changed", 409},
		{"submitted", 409},
		{"unresolved operation", 409},
		{"waiting", 409}, {"paused", 409},
		{"result awaiting delivery", 409},
		{"cancelled main", 409},
		{"activated consumer", 409},
		{"closed step", 409},
		{"missing team", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, store, id := newExecutionRetryFixture(t)
			role := authpkg.RoleAdmin
			body := retryExecutionBody
			task := retryRecord(t, h, id)
			exec := coordinationMap(task, "execution")
			main := retryRecord(t, h, "main")
			switch tc.name {
			case "worker":
				role = authpkg.RoleWorker
			case "leader":
				role = authpkg.RoleTeamLeader
			case "override assignee":
				body = strings.Replace(body, "{", `{"assignedTo":"different",`, 1)
			case "manager":
				role = authpkg.RoleManager
			case "missing reason":
				body = strings.Replace(body, "test run stalled", "  ", 1)
			case "different main":
				body = strings.Replace(body, `"main"`, `"wrong"`, 1)
			case "generation changed":
				exec["generation"] = 2
			case "submitted":
				task["status"] = "submitted"
				task["submission_id"] = "s"
			case "waiting":
				task["session_state"] = "waiting_approval"
			case "paused":
				task["session_state"] = "paused"
			case "unresolved operation":
				exec["checkpoint"] = map[string]any{"operation": map[string]any{"id": "write", "state": "unknown"}}
			case "result awaiting delivery":
				exec["checkpoint"] = map[string]any{"delivery": "pending", "result": map[string]any{"key": "saved"}}
			case "cancelled main":
				main["status"] = "cancelled"
			case "closed step":
				main["tasks"].([]any)[0].(map[string]any)["status"] = "completed"
			case "activated consumer":
				main["tasks"].([]any)[2].(map[string]any)["status"] = "assigned"
			}
			putTask(store, retryKey(id), task)
			putTask(store, retryKey("main"), main)
			mux := retryExecutionMux(t, h, role)
			w := httptest.NewRecorder()
			if tc.name == "wrong team" {
				r := httptest.NewRequest("POST", "/api/v1/tasks/"+id+"/retry-execution?team=other", strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer test")
				mux.ServeHTTP(w, r)
			} else if tc.name == "missing team" {
				r := httptest.NewRequest("POST", "/api/v1/tasks/"+id+"/retry-execution", strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer test")
				mux.ServeHTTP(w, r)
			} else {
				w = postExecutionRetry(mux, id, body)
			}
			if w.Code != tc.code || retryRecord(t, h, id)["task_revision"] != nil || len(coordinationMap(retryRecord(t, h, "main"), "task_attempts")) != 0 {
				t.Fatal(w.Code, w.Body.String())
			}
		})
	}
}

type retryPlanWriteFailure struct {
	*ossfake.Memory
	fail              bool
	beforeChildCommit func()
}

func (s *retryPlanWriteFailure) PutObjectIfMatchStrict(ctx context.Context, key string, body []byte, etag string) error {
	if s.beforeChildCommit != nil && key != retryKey("main") {
		f := s.beforeChildCommit
		s.beforeChildCommit = nil
		f()
	}
	if s.fail && key == retryKey("main") {
		return errors.New("injected plan write failure")
	}
	return s.Memory.PutObjectIfMatchStrict(ctx, key, body, etag)
}

func TestRetryExecutionRecovery(t *testing.T) {
	h, store, id := newExecutionRetryFixture(t)
	fail := &retryPlanWriteFailure{Memory: store, fail: true}
	h.oss = fail
	mux := retryExecutionMux(t, h, authpkg.RoleAdmin)
	w := postExecutionRetry(mux, id, retryExecutionBody)
	if w.Code != 202 || !strings.Contains(w.Body.String(), "pending") || retryRecord(t, h, id)["status"] != "revision" {
		t.Fatal(w.Code, w.Body.String())
	}
	fail.fail = false
	h.recoverTaskNotifications(t.Context())
	if len(coordinationMap(retryRecord(t, h, "main"), "task_attempts")) != 1 {
		t.Fatal("recovery did not project replacement")
	}
	if w := postExecutionRetry(mux, id, retryExecutionBody); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := postExecutionRetry(mux, id, strings.Replace(retryExecutionBody, "stalled", "different", 1)); w.Code != 409 {
		t.Fatal("conflicting retry", w.Code)
	}
}

// Interleave the winning operation immediately before the strict child write.
// The losing request must not silently repeat against a different snapshot.
func TestRetryExecutionCompetingWrite(t *testing.T) {
	for _, winner := range []string{"submission", "cancellation", "retry"} {
		t.Run(winner, func(t *testing.T) {
			h, store, id := newExecutionRetryFixture(t)
			admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "operator"}
			hook := &retryPlanWriteFailure{Memory: store}
			h.oss = hook
			mux := retryExecutionMux(t, h, authpkg.RoleAdmin)
			var saved string
			hook.beforeChildCommit = func() {
				switch winner {
				case "submission":
					saved = submitPlannedCandidate(t, h, store, id, "worker-cr", "winning candidate")
				case "cancellation":
					if w := callMainCancellation(h, admin, "stop"); w.Code != 200 {
						t.Fatal(w.Body.String())
					}
				case "retry":
					if w := postExecutionRetry(mux, id, retryExecutionBody); w.Code != 200 {
						t.Fatal(w.Body.String())
					}
				}
			}
			w := postExecutionRetry(mux, id, retryExecutionBody)
			if w.Code != 409 || hook.beforeChildCommit != nil {
				t.Fatalf("loser: %d %s", w.Code, w.Body.String())
			}
			current := retryRecord(t, h, id)
			main := retryRecord(t, h, "main")
			if winner == "retry" {
				if current["status"] != "revision" || len(coordinationMap(main, "task_attempts")) != 1 {
					t.Fatal("duplicate retry")
				}
				return
			}
			if current["task_revision"] != nil || len(coordinationMap(main, "task_attempts")) != 0 {
				t.Fatal("overwrote winner")
			}
			if winner == "submission" && (saved == "" || current["submission_id"] != saved) {
				t.Fatal("lost candidate")
			}
			if winner == "cancellation" && (main["status"] != "cancelled" || current["status"] != "cancelled") {
				t.Fatal("lost cancellation")
			}
		})
	}
}

func TestRetryExecutionPreservesApprovalAndSibling(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	plan := planRequest()
	plan.Nodes[0].RequireHumanApproval = true
	if w := callPlan(h, leader, plan); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	id := taskPlanExecutionID("alpha", "main", "A")
	sibling := taskPlanExecutionID("alpha", "main", "B")
	retryClaim(t, h, store, id)
	retryClaim(t, h, store, sibling)
	before, _ := store.GetObject(t.Context(), retryKey(sibling))
	mux := retryExecutionMux(t, h, authpkg.RoleAdmin)
	w := postExecutionRetry(mux, id, retryExecutionBody)
	var result struct{ ReplacementTaskID string }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	replacement := result.ReplacementTaskID
	if retryRecord(t, h, replacement)["decision_class"] != "r1" {
		t.Fatal("approval requirement dropped")
	}
	sub := submitPlannedCandidate(t, h, store, replacement, "worker-cr", "needs approval")
	if sub == "" || retryRecord(t, h, replacement)["status"] != "submitted" {
		t.Fatal("approval bypassed")
	}
	after, _ := store.GetObject(t.Context(), retryKey(sibling))
	if string(before) != string(after) {
		t.Fatal("sibling changed")
	}
}

func TestRetryExecutionTeamScope(t *testing.T) {
	for _, tc := range []struct {
		role, name, team, mxid string
		want                   int
	}{
		{authpkg.RoleHuman, "owner", "alpha", "@owner:test", 200},
		{authpkg.RoleHuman, "member", "alpha", "@member:test", 403},
		{authpkg.RoleHuman, "owner", "alpha", "@other:test", 403},
		{authpkg.RoleHuman, "owner", "beta", "@owner:test", 404},
		{authpkg.RoleTeamLeader, "lead-cr", "alpha", "", 200},
		{authpkg.RoleTeamLeader, "lead-cr", "beta", "", 404},
		{authpkg.RoleTeamLeader, "former", "alpha", "", 403},
	} {
		t.Run(tc.role+tc.name+tc.team, func(t *testing.T) {
			h, _, id := newExecutionRetryFixture(t)
			var team v1beta1.Team
			if err := h.client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "alpha"}, &team); err != nil {
				t.Fatal(err)
			}
			team.Spec.Admin = &v1beta1.TeamAdminSpec{Name: "owner", MatrixUserID: "@owner:test"}
			if err := h.client.Update(t.Context(), &team); err != nil {
				t.Fatal(err)
			}
			mux := retryIdentityMux(t, h, &authpkg.CallerIdentity{Role: tc.role, Username: tc.name, Team: tc.team, MatrixUserID: tc.mxid})
			w := postExecutionRetry(mux, id, retryExecutionBody)
			if w.Code != tc.want {
				t.Fatalf("%d: %s", w.Code, w.Body.String())
			}
			if tc.want != 200 && retryRecord(t, h, id)["status"] != "in_progress" {
				t.Fatal("unauthorized mutation")
			}
		})
	}
}
