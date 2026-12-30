package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/test/testutil/mocks"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestTaskRecoveryUsesActualHarnessInsteadOfDesiredSpec(t *testing.T) {
	worker := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default"}, Spec: v1beta1.WorkerSpec{Runtime: "codex"}}
	b := mocks.NewMockWorkerBackend()
	actualRuntime := "hermes"
	b.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
		return &backend.WorkerResult{Status: backend.StatusRunning, InstanceID: "actual-start", Runtime: actualRuntime}, nil
	}
	h := NewTaskRecoveryHandler(nil, ServerDeps{Namespace: "default", Client: fake.NewClientBuilder().WithScheme(newTaskTestScheme(t)).WithObjects(worker).Build(), Backend: backend.NewRegistry([]backend.WorkerBackend{b})})
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alice", Team: "team"}
	id, runtime, err := h.currentInstance(t.Context(), caller)
	if err != nil || runtime != "hermes" || id != "mock/actual-start" {
		t.Fatalf("actual instance: %q %q %v", id, runtime, err)
	}
	actualRuntime = ""
	if _, _, err := h.currentInstance(t.Context(), caller); err == nil {
		t.Fatal("unverifiable legacy runtime used desired spec as proof")
	}
}

func TestTaskRecoveryReclaimsReleasedOwnTurnWithNewGeneration(t *testing.T) {
	store := ossfake.NewMemory()
	putTask(store, taskMetaKey, taskMeta(map[string]any{"assigned_to": "alpha-dev", "status": "in_progress",
		"execution": taskExecution{Generation: 3, InstanceID: "current-start", ProcessID: "own-process", Runtime: "qwenpaw", State: "released", Checkpoint: &taskCheckpoint{Version: 2}}}))
	h := NewTaskRecoveryHandler(newTaskTestHandler(t, store, teamWithRoster("alpha-team")), ServerDeps{})
	h.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return "current-start", "qwenpaw", nil
	}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alpha-dev", Team: "alpha-team"}
	for range 2 {
		request := withCaller(httptest.NewRequest("POST", "/api/v1/tasks/t1/execution?team=alpha-team", strings.NewReader(`{"action":"claim","instance_id":"current-start","process_id":"own-process"}`)), caller)
		request.SetPathValue("id", "t1")
		request.Header.Set("If-Match", taskMetaETag(t, store, taskMetaKey))
		request.Header.Set("X-AgentTeams-Process-ID", "own-process")
		response := httptest.NewRecorder()
		h.UpdateExecution(response, request)
		var result struct{ Execution taskExecution }
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.Execution.Generation != 4 || len(result.Execution.RetiredRuns) != 1 || result.Execution.State != "active" {
			t.Fatalf("released native turn must restart once: %d %s", response.Code, response.Body)
		}
	}
}

func TestTaskCheckpointRetainsDurableArtifactsAndVerifiedOperation(t *testing.T) {
	store := ossfake.NewMemory()
	data := []byte("verified step output")
	sum := sha256.Sum256(data)
	artifact := taskArtifact{Key: "teams/alpha-team/shared/tasks/t1/output/one", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}
	for _, key := range []string{artifact.Key, artifact.Key + "-replacement"} {
		if err := store.PutObject(t.Context(), key, data); err != nil {
			t.Fatal(err)
		}
	}
	h := NewTaskRecoveryHandler(newTaskTestHandler(t, store, teamWithRoster("alpha-team")), ServerDeps{})
	old := &taskCheckpoint{Version: 1, CompletedSteps: []string{"one"}, Artifacts: []taskArtifact{artifact},
		Operation: &taskOperation{ID: "step-one", State: "verified", Evidence: "persisted receipt SHA256=" + artifact.SHA256}}
	for _, change := range []string{"drop-artifacts", "replace-artifact", "drop-verified-operation", "rewrite-evidence", "restart-verified-operation"} {
		t.Run(change, func(t *testing.T) {
			op := *old.Operation
			next := &taskCheckpoint{Version: 2, CompletedSteps: []string{"one"}, Artifacts: []taskArtifact{artifact}, Operation: &op}
			switch change {
			case "drop-artifacts":
				next.Artifacts = nil
			case "replace-artifact":
				next.Artifacts[0].Key += "-replacement"
			case "rewrite-evidence":
				next.Operation.Evidence = "test"
			case "drop-verified-operation":
				next.Operation = nil
			case "restart-verified-operation":
				next.Operation.State = "started"
			}
			if err := h.validateCheckpoint(t.Context(), taskMetaKey, old, next); err == nil {
				t.Fatal("checkpoint discarded durable completion evidence")
			}
		})
	}
	next := &taskCheckpoint{Version: 2, CompletedSteps: []string{"one"}, Artifacts: []taskArtifact{artifact},
		Operation: &taskOperation{ID: "step-two", State: "started"}}
	if err := h.validateCheckpoint(t.Context(), taskMetaKey, old, next); err != nil {
		t.Fatalf("retained evidence must permit the next step: %v", err)
	}
}

func TestTaskCheckpointRequiresOperationStartBeforeVerification(t *testing.T) {
	h := &TaskRecoveryHandler{}
	verified := &taskCheckpoint{Version: 1, Operation: &taskOperation{ID: "effect-one", State: "verified", Evidence: "persisted receipt"}}
	if err := h.validateCheckpoint(t.Context(), taskMetaKey, nil, verified); err == nil {
		t.Fatal("unregistered side effect was declared verified")
	}
	started := &taskCheckpoint{Version: 1, Operation: &taskOperation{ID: "effect-one", State: "started"}}
	if err := h.validateCheckpoint(t.Context(), taskMetaKey, nil, started); err != nil {
		t.Fatal(err)
	}
	verified.Version = 2
	if err := h.validateCheckpoint(t.Context(), taskMetaKey, started, verified); err != nil {
		t.Fatalf("registered operation could not be verified: %v", err)
	}
	next := &taskCheckpoint{Version: 3, Operation: &taskOperation{ID: "effect-two", State: "verified", Evidence: "another receipt"}}
	if err := h.validateCheckpoint(t.Context(), taskMetaKey, verified, next); err == nil {
		t.Fatal("next operation skipped its durable start")
	}
}

func TestTaskRecoveryFencesCheckpointAndProcess(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	putTask(store, taskMetaKey, taskMeta(map[string]any{"assigned_to": "alpha-dev"}))
	project := newTaskTestHandler(t, store, teamWithRoster("alpha-team"))
	h := NewTaskRecoveryHandler(project, ServerDeps{})
	instance := "container-one/started-one"
	h.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) { return instance, "codex", nil }
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alpha-dev", Team: "alpha-team"}
	call := func(action, process string, checkpoint any) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"action": action, "instance_id": instance, "process_id": process, "checkpoint": checkpoint})
		r := withCaller(httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/execution?team=alpha-team", strings.NewReader(string(body))), caller)
		r.SetPathValue("id", "t1")
		r.Header.Set("If-Match", taskMetaETag(t, store, taskMetaKey))
		w := httptest.NewRecorder()
		h.UpdateExecution(w, r)
		return w
	}
	if r := call("claim", "process-one", nil); r.Code != 200 {
		t.Fatalf("claim: %d %s", r.Code, r.Body)
	}
	if r := call("claim", "competing-process", nil); r.Code != 409 {
		t.Fatalf("concurrent execution: %d %s", r.Code, r.Body)
	}
	artifact := []byte("step one completed once")
	sum := sha256.Sum256(artifact)
	key := "teams/alpha-team/shared/tasks/t1/checkpoints/one.txt"
	cp := map[string]any{"version": 1, "completed_steps": []string{"one"}, "remaining_steps": []string{"two", "three"}, "artifacts": []map[string]any{{"key": key, "sha256": hex.EncodeToString(sum[:]), "size": len(artifact)}}}
	if r := call("checkpoint", "process-one", cp); r.Code != 409 {
		t.Fatalf("missing artifact: %d %s", r.Code, r.Body)
	}
	if err := store.PutObject(ctx, key, artifact); err != nil {
		t.Fatal(err)
	}
	if r := call("checkpoint", "process-one", cp); r.Code != 200 {
		t.Fatalf("checkpoint: %d %s", r.Code, r.Body)
	}
	if r := call("checkpoint", "process-one", cp); r.Code != 409 {
		t.Fatalf("old checkpoint: %d %s", r.Code, r.Body)
	}
	unknown := map[string]any{"version": 2, "completed_steps": []string{"one"}, "remaining_steps": []string{"two", "three"}, "artifacts": cp["artifacts"], "operation": map[string]any{"id": "external-write", "state": "started"}}
	if r := call("checkpoint", "process-one", unknown); r.Code != 200 {
		t.Fatalf("record operation: %d %s", r.Code, r.Body)
	}
	instance = "container-two/started-two"
	if r := call("checkpoint", "process-one", map[string]any{"version": 2}); r.Code != 409 {
		t.Fatalf("old process: %d %s", r.Code, r.Body)
	}
	if r := call("claim", "process-two", nil); r.Code != 200 {
		t.Fatalf("replacement: %d %s", r.Code, r.Body)
	}
	data, _ := store.GetObject(ctx, taskMetaKey)
	var task map[string]any
	_ = json.Unmarshal(data, &task)
	execution := task["execution"].(map[string]any)
	if task["status"] != "in_progress" || task["task_id"] != "t1" || execution["generation"] != float64(2) || execution["state"] != "needs_verification" || execution["checkpoint"].(map[string]any)["version"] != float64(2) {
		t.Fatalf("lost task continuity: %s", data)
	}
	retired := execution["retired_runs"].([]any)
	if len(retired) != 1 || retired[0].(map[string]any)["generation"] != float64(1) || retired[0].(map[string]any)["kind"] != "failed" {
		t.Fatalf("lost retired run needed for progress recovery: %s", data)
	}
	if r := call("checkpoint", "process-two", map[string]any{"version": 3, "completed_steps": []string{"one", "two"}}); r.Code != 409 {
		t.Fatalf("blind replay: %d %s", r.Code, r.Body)
	}
	verified := map[string]any{"version": 3, "completed_steps": []string{"one", "two"}, "remaining_steps": []string{"three"}, "artifacts": cp["artifacts"], "operation": map[string]any{"id": "external-write", "state": "verified", "evidence": "external idempotency key returned object 123"}}
	if r := call("checkpoint", "process-two", verified); r.Code != 200 {
		t.Fatalf("verify side effect: %d %s", r.Code, r.Body)
	}
	if r := call("checkpoint", "process-two", map[string]any{"version": 4, "completed_steps": []string{"one"}}); r.Code != 409 {
		t.Fatalf("lost step two: %d %s", r.Code, r.Body)
	}
	// A generic metadata commit cannot erase the execution fence.
	delete(task, "execution")
	if r := putTaskMetaRequest(t, project, "t1", taskMetaETag(t, store, taskMetaKey), taskMetaBody(task), caller); r.Code != 403 {
		t.Fatalf("erased fence: %d %s", r.Code, r.Body)
	}
	// Cancellation stays authoritative even for the current process.
	task["status"] = "cancelled"
	putTask(store, taskMetaKey, task)
	if r := call("claim", "process-two", nil); r.Code != 409 {
		t.Fatalf("cancelled task: %d %s", r.Code, r.Body)
	}
}

func TestRecoverableTasksOnlyReturnsOwnAssignments(t *testing.T) {
	store := ossfake.NewMemory()
	project := newTaskTestHandler(t, store, teamWithRoster("alpha-team"), teamWithRoster("other-team"))
	for _, tc := range []struct{ key, owner, status string }{
		{taskMetaKey, "alpha-dev", "in_progress"},
		{"teams/alpha-team/shared/tasks/other/meta.json", "someone-else", "in_progress"},
		{"teams/alpha-team/shared/tasks/done/meta.json", "alpha-dev", "completed"},
		{"teams/other-team/shared/tasks/foreign/meta.json", "alpha-dev", "in_progress"},
	} {
		parts := strings.Split(tc.key, "/")
		putTask(store, tc.key, taskMeta(map[string]any{"task_id": parts[len(parts)-2], "assigned_to": tc.owner, "status": tc.status}))
	}
	h := NewTaskRecoveryHandler(project, ServerDeps{})
	h.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return "instance", "hermes", nil
	}
	r := withCaller(httptest.NewRequest("GET", "/api/v1/tasks/recoverable", nil), &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alpha-dev", Team: "alpha-team"})
	w := httptest.NewRecorder()
	h.ListRecoverableTasks(w, r)
	if w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	var result struct {
		Tasks []json.RawMessage `json:"tasks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.Tasks) != 1 {
		t.Fatalf("scope leaked: %s (%v)", w.Body, err)
	}
	for _, tc := range []struct {
		query       string
		code, count int
	}{
		{"team=alpha-team&task_id=t1", 200, 1},
		{"team=alpha-team&task_id=other", 200, 0},
		{"team=alpha-team&task_id=done", 200, 0},
		{"team=alpha-team&task_id=missing", 200, 0},
		{"team=other-team&task_id=foreign", 200, 0},
		{"team=alpha-team&task_id=../other", 400, 0},
		{"task_id=t1", 400, 0},
		{"team=alpha-team&task_id=t1&leaderChecks=1", 400, 0},
	} {
		r.URL.RawQuery = tc.query
		w := httptest.NewRecorder()
		h.ListRecoverableTasks(w, r)
		if w.Code != tc.code || (tc.code == 200 && (json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Tasks) != tc.count)) {
			t.Errorf("%s: %d %s", tc.query, w.Code, w.Body)
		}
	}
}

func TestStandaloneWorkerDiscoveryIsEmptyWithoutInspectingStorageOrBackend(t *testing.T) {
	h := NewTaskRecoveryHandler(nil, ServerDeps{})
	r := withCaller(httptest.NewRequest("GET", "/api/v1/tasks/recoverable", nil), &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "solo"})
	w := httptest.NewRecorder()
	h.ListRecoverableTasks(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"tasks":[]`) {
		t.Fatalf("standalone discovery: %d %s", w.Code, w.Body)
	}
}

func TestCoordinatingMainTaskCannotEnterWorkerRecovery(t *testing.T) {
	for _, kind := range []string{"main", "execution", ""} {
		t.Run(kind, func(t *testing.T) {
			store := ossfake.NewMemory()
			putTask(store, taskMetaKey, taskMeta(map[string]any{"assigned_to": "alpha-leader", "status": "in_progress", "task_kind": kind}))
			h := NewTaskRecoveryHandler(newTaskTestHandler(t, store, teamWithRoster("alpha-team")), ServerDeps{})
			h.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
				return "instance", "qwenpaw", nil
			}
			caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "alpha-leader", Team: "alpha-team"}
			w := httptest.NewRecorder()
			h.ListRecoverableTasks(w, withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/tasks/recoverable", nil), caller))
			var result struct {
				Tasks []json.RawMessage `json:"tasks"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &result); w.Code != http.StatusOK || err != nil {
				t.Fatalf("list: %d %s (%v)", w.Code, w.Body, err)
			}
			wantCount, wantStatus := 1, http.StatusOK
			if kind == "main" {
				wantCount, wantStatus = 0, http.StatusConflict
			}
			if len(result.Tasks) != wantCount {
				t.Errorf("recoverable count = %d, want %d", len(result.Tasks), wantCount)
			}
			r := withCaller(httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/execution?team=alpha-team", strings.NewReader(`{"action":"claim","instance_id":"instance","process_id":"native-process"}`)), caller)
			r.SetPathValue("id", "t1")
			r.Header.Set("If-Match", taskMetaETag(t, store, taskMetaKey))
			w = httptest.NewRecorder()
			h.UpdateExecution(w, r)
			if w.Code != wantStatus {
				t.Errorf("claim = %d %s, want %d", w.Code, w.Body, wantStatus)
			}
		})
	}
}

func TestTaskRecoveryUsesCurrentAssigneeAfterRedelegation(t *testing.T) {
	store := ossfake.NewMemory()
	putTask(store, taskMetaKey, taskMeta(map[string]any{"assigned_to": "alpha-dev", "status": "assigned"}))
	project := newTaskTestHandler(t, store, teamWithRoster("alpha-team"))
	h := NewTaskRecoveryHandler(project, ServerDeps{})
	h.instance = func(_ context.Context, caller *authpkg.CallerIdentity) (string, string, error) {
		return caller.Username + "/start", "hermes", nil
	}
	worker := func(name string) *authpkg.CallerIdentity {
		return &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: name, Team: "alpha-team"}
	}
	old, next := worker("alpha-dev"), worker("beta-dev")
	list := func(caller *authpkg.CallerIdentity) int {
		t.Helper()
		w := httptest.NewRecorder()
		h.ListRecoverableTasks(w, withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/tasks/recoverable", nil), caller))
		var result struct {
			Tasks []json.RawMessage `json:"tasks"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); w.Code != http.StatusOK || err != nil {
			t.Fatalf("discovery for %s: %d %s (%v)", caller.Username, w.Code, w.Body, err)
		}
		return len(result.Tasks)
	}
	claim := func(caller *authpkg.CallerIdentity, etag string) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"action": "claim", "instance_id": caller.Username + "/start", "process_id": caller.Username + ":process"})
		r := withCaller(httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/execution?team=alpha-team", strings.NewReader(string(body))), caller)
		r.SetPathValue("id", "t1")
		r.Header.Set("If-Match", etag)
		w := httptest.NewRecorder()
		h.UpdateExecution(w, r)
		return w
	}
	if r := claim(old, taskMetaETag(t, store, taskMetaKey)); r.Code != http.StatusOK {
		t.Fatalf("original owner claim: %d %s", r.Code, r.Body)
	}
	data, err := store.GetObject(t.Context(), taskMetaKey)
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatal(err)
	}
	meta["assigned_to"] = json.RawMessage(`"beta-dev"`)
	updated, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	leader := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "alpha-lead", Team: "alpha-team"}
	if r := putTaskMetaRequest(t, project, "t1", contentETag(data), string(updated), leader); r.Code != http.StatusOK {
		t.Fatalf("redelegate: %d %s", r.Code, r.Body)
	}
	if list(old) != 0 || list(next) != 1 {
		t.Fatal("recovery discovery did not follow the new assignee")
	}
	etag := taskMetaETag(t, store, taskMetaKey)
	if r := claim(old, etag); r.Code != http.StatusForbidden {
		t.Fatalf("claim by replaced assignee: %d %s", r.Code, r.Body)
	}
	r := claim(next, etag)
	var result struct {
		Execution taskExecution `json:"execution"`
		Task      struct {
			ID string `json:"task_id"`
		} `json:"task"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &result); r.Code != http.StatusOK || err != nil ||
		result.Task.ID != "t1" || result.Execution.Generation != 2 || result.Execution.ProcessID != "beta-dev:process" {
		t.Fatalf("replacement owner claim: %d %s (%v)", r.Code, r.Body, err)
	}
}

func TestTaskRecoveryPendingReplyCannotBeReplacedOrDropped(t *testing.T) {
	store := ossfake.NewMemory()
	body := []byte("Saved answer")
	sum := sha256.Sum256(body)
	key := "teams/alpha-team/shared/tasks/t1/checkpoints/reply.txt"
	other := "teams/alpha-team/shared/tasks/t1/checkpoints/other.txt"
	for _, artifact := range []string{key, other} {
		if err := store.PutObject(t.Context(), artifact, body); err != nil {
			t.Fatal(err)
		}
	}
	result := taskArtifact{Key: key, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body))}
	old := &taskCheckpoint{Version: 1, Result: &result, Delivery: "pending", ReplyTxn: "stable"}
	h := NewTaskRecoveryHandler(newTaskTestHandler(t, store, teamWithRoster("alpha-team")), ServerDeps{})
	for _, change := range []string{"drop", "replace", "transaction", "delivery"} {
		t.Run(change, func(t *testing.T) {
			copy := result
			next := &taskCheckpoint{Version: 2, Result: &copy, Delivery: "pending", ReplyTxn: "stable"}
			switch change {
			case "drop":
				next.Result, next.Delivery, next.ReplyTxn = nil, "", ""
			case "replace":
				next.Result.Key = other
			case "transaction":
				next.ReplyTxn = "different"
			case "delivery":
				next.Delivery = ""
			}
			if err := h.validateCheckpoint(t.Context(), taskMetaKey, old, next); err == nil {
				t.Fatal("pending saved reply was changed before delivery acknowledgement")
			}
		})
	}
	next := &taskCheckpoint{Version: 2, Result: &result, Delivery: "delivered", ReplyTxn: "stable", ReplyEvent: "$sent"}
	if err := h.validateCheckpoint(t.Context(), taskMetaKey, old, next); err != nil {
		t.Fatalf("same saved reply must accept delivery acknowledgement: %v", err)
	}
	// A scan can reclaim its own generation without starting a new native turn.
	// A checkpoint that copies an old receipt cannot seal more work.
	owner := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alpha-dev", Team: "alpha-team"}
	h.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return "instance", "codex", nil
	}
	initial := taskExecution{Generation: 3, InstanceID: "instance", ProcessID: "proc", Runtime: "codex", State: "active"}
	putTask(store, taskMetaKey, taskMeta(map[string]any{"assigned_to": owner.Username, "execution": initial}))
	update := func(action string, cp *taskCheckpoint, wantAck uint64) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"action": action, "instance_id": "instance", "process_id": "proc", "checkpoint": cp})
		r := withCaller(httptest.NewRequest("POST", "/api/v1/tasks/t1/execution?team=alpha-team", strings.NewReader(string(body))), owner)
		r.SetPathValue("id", "t1")
		r.Header.Set("If-Match", taskMetaETag(t, store, taskMetaKey))
		w := httptest.NewRecorder()
		h.UpdateExecution(w, r)
		var result struct{ Execution taskExecution }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Execution.ReplyGeneration != wantAck {
			t.Fatalf("%s: %d %s", action, w.Code, w.Body)
		}
	}
	update("checkpoint", old, 3)
	update("checkpoint", next, 3)
	update("claim", nil, 3)
	next.Version++
	update("checkpoint", next, 0)

}

func TestSubmittedTaskRecoversPersistedReportWithoutReexecuting(t *testing.T) {
	for _, reportPath := range []string{"result.md", "reports/final.md", "artifacts/detailed"} {
		t.Run(reportPath, func(t *testing.T) {
			store := ossfake.NewMemory()
			meta := map[string]any{"assigned_to": "alpha-dev", "status": "submitted", "submission_id": "submission-one", "result_path": "shared/tasks/t1/" + reportPath,
				"execution": taskExecution{Generation: 1, InstanceID: "old-instance", ProcessID: "old-process", Runtime: "codex", State: "released",
					Checkpoint: &taskCheckpoint{Version: 3, CompletedSteps: []string{"one", "two", "three"}, RemainingSteps: []string{}}}}
			const summary = "反方结辩"
			if reportPath == "artifacts/detailed" {
				meta["status"] = "completed"
				meta["task_submission"] = taskSubmission{ID: "submission-one", Request: taskSubmitRequest{Summary: summary, Report: "DOCX verification and full report"}}
			}
			putTask(store, taskMetaKey, taskMeta(meta))
			project := newTaskTestHandler(t, store, teamWithRoster("alpha-team"))
			h := NewTaskRecoveryHandler(project, ServerDeps{})
			h.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
				return "new-instance", "hermes", nil
			}
			claim := func() *httptest.ResponseRecorder {
				r := withCaller(httptest.NewRequest("POST", "/api/v1/tasks/t1/execution?team=alpha-team", strings.NewReader(`{"action":"claim","instance_id":"new-instance","process_id":"new-process"}`)), &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alpha-dev", Team: "alpha-team"})
				r.SetPathValue("id", "t1")
				r.Header.Set("If-Match", taskMetaETag(t, store, taskMetaKey))
				w := httptest.NewRecorder()
				h.UpdateExecution(w, r)
				return w
			}
			if missing := claim(); missing.Code != 409 {
				t.Fatalf("missing report must fail closed: %d %s", missing.Code, missing.Body)
			}
			report := []byte("All steps completed once. Saved before the Worker stopped.")
			want := string(report)
			if reportPath == "artifacts/detailed" {
				report = []byte("DOCX verification and full report")
				want = summary
			}
			if err := store.PutObject(t.Context(), "teams/alpha-team/shared/tasks/t1/"+reportPath, report); err != nil {
				t.Fatal(err)
			}
			w := claim()
			var result struct {
				Execution   taskExecution `json:"execution"`
				SavedResult string        `json:"saved_result"`
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
				t.Fatalf("recover saved report: %d %s", w.Code, w.Body)
			}
			cp := result.Execution.Checkpoint
			if result.SavedResult != want || cp == nil || cp.Version != 4 || len(cp.CompletedSteps) != 3 || cp.Delivery != "pending" || cp.ReplyTxn == "" || cp.Result == nil {
				t.Fatalf("saved submission lost delivery: %s", w.Body)
			}
			digest := sha256.Sum256([]byte(want))
			if cp.Result.Size != int64(len(want)) || cp.Result.SHA256 != hex.EncodeToString(digest[:]) {
				t.Fatal("Matrix reply differs from the saved result bytes")
			}
			repeated := claim()
			var retry struct {
				SavedResult string        `json:"saved_result"`
				Execution   taskExecution `json:"execution"`
			}
			if repeated.Code != 200 || json.Unmarshal(repeated.Body.Bytes(), &retry) != nil || retry.SavedResult != want || retry.Execution.Checkpoint.ReplyTxn != cp.ReplyTxn || retry.Execution.Checkpoint.Version != cp.Version {
				t.Fatalf("delivery retry changed its identity: %d %s", repeated.Code, repeated.Body)
			}
			if err := store.PutObject(t.Context(), cp.Result.Key, []byte("changed after submission")); err != nil {
				t.Fatal(err)
			}
			if changed := claim(); changed.Code != 409 {
				t.Fatalf("changed persisted result must fail closed: %d %s", changed.Code, changed.Body)
			}
		})
	}
}

func TestCompletedTaskRecoversReportAcceptedBeforeWorkerSavedReply(t *testing.T) {
	store := ossfake.NewMemory()
	report := []byte("The Leader accepted this persisted result before the Worker saved its reply checkpoint.")
	key := "teams/alpha-team/shared/tasks/t1/result.md"
	if err := store.PutObject(t.Context(), key, report); err != nil {
		t.Fatal(err)
	}
	putTask(store, taskMetaKey, taskMeta(map[string]any{
		"assigned_to": "alpha-dev", "status": "completed", "submission_id": "submission-one",
		"result_path": "shared/tasks/t1/result.md",
		"execution": taskExecution{Generation: 1, InstanceID: "old-instance", ProcessID: "old-process",
			Runtime: "hermes", State: "active",
			Checkpoint: &taskCheckpoint{Version: 6, CompletedSteps: []string{"one", "two", "three"}}},
	}))
	h := NewTaskRecoveryHandler(newTaskTestHandler(t, store, teamWithRoster("alpha-team")), ServerDeps{})
	h.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return "new-instance", "hermes", nil
	}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alpha-dev", Team: "alpha-team"}
	discover := func() string {
		r := withCaller(httptest.NewRequest("GET", "/api/v1/tasks/recoverable", nil), caller)
		w := httptest.NewRecorder()
		h.ListRecoverableTasks(w, r)
		if w.Code != 200 {
			t.Fatalf("discover: %d %s", w.Code, w.Body)
		}
		return w.Body.String()
	}
	if !strings.Contains(discover(), `"task_id":"t1"`) {
		t.Fatal("completed Task with a saved report was omitted from recovery")
	}
	execute := func(action, instance, process string, checkpoint *taskCheckpoint) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"action": action, "instance_id": instance, "process_id": process, "checkpoint": checkpoint,
		})
		r := withCaller(httptest.NewRequest("POST", "/api/v1/tasks/t1/execution?team=alpha-team", strings.NewReader(string(body))), caller)
		r.SetPathValue("id", "t1")
		r.Header.Set("If-Match", taskMetaETag(t, store, taskMetaKey))
		w := httptest.NewRecorder()
		h.UpdateExecution(w, r)
		return w
	}
	if attempted := execute("checkpoint", "new-instance", "new-process", &taskCheckpoint{Version: 7}); attempted.Code != 409 {
		t.Fatalf("completed Task accepted a checkpoint before claiming its report: %d %s", attempted.Code, attempted.Body)
	}
	w := execute("claim", "new-instance", "new-process", nil)
	var reply struct {
		Task        map[string]json.RawMessage `json:"task"`
		Execution   taskExecution              `json:"execution"`
		SavedResult string                     `json:"saved_result"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
		t.Fatalf("claim saved report: %d %s", w.Code, w.Body)
	}
	cp := reply.Execution.Checkpoint
	if cp == nil || cp.Version != 7 || cp.Delivery != "pending" || cp.Result == nil || cp.Result.Key != key ||
		reply.SavedResult != string(report) || string(reply.Task["status"]) != `"completed"` || reply.Execution.Generation != 2 {
		t.Fatalf("claim did not preserve completed status and pending delivery: %s", w.Body)
	}
	duplicate := execute("claim", "new-instance", "new-process", nil)
	var retry struct{ Execution taskExecution }
	if duplicate.Code != 200 || json.Unmarshal(duplicate.Body.Bytes(), &retry) != nil ||
		retry.Execution.Checkpoint.ReplyTxn != cp.ReplyTxn || retry.Execution.Checkpoint.Version != cp.Version {
		t.Fatalf("retry changed the delivery identity: %d %s", duplicate.Code, duplicate.Body)
	}
	invalid := *cp
	invalid.Version++
	invalid.CompletedSteps = append(append([]string(nil), cp.CompletedSteps...), "unexpected")
	if attempted := execute("checkpoint", "new-instance", "new-process", &invalid); attempted.Code != 409 {
		t.Fatalf("completed Task allowed new steps: %d %s", attempted.Code, attempted.Body)
	}
	cp.Version++
	cp.Delivery, cp.ReplyEvent = "delivered", "$final"
	if delivered := execute("checkpoint", "new-instance", "new-process", cp); delivered.Code != 200 {
		t.Fatalf("acknowledge delivery: %d %s", delivered.Code, delivered.Body)
	}
	if strings.Contains(discover(), `"task_id":"t1"`) {
		t.Fatal("completed Task remained recoverable after delivery")
	}
}

func TestTaskRecoveryContinuesIndependentWorkAfterLostReceipt(t *testing.T) {
	h, store, caller, _ := taskSubmitFixture(t)
	key := "teams/alpha/shared/tasks/t1/meta.json"
	b, _ := store.GetObject(t.Context(), key)
	var task map[string]any
	json.Unmarshal(b, &task)
	op := taskOperation{ID: "tools:" + strings.Repeat("a", 64), State: "started", Evidence: "original manifest"}
	run := taskExecution{Generation: 1, InstanceID: "old", ProcessID: "old", State: "needs_verification", Checkpoint: &taskCheckpoint{Version: 3, CompletedSteps: []string{"saved"}, Operation: &op}}
	task["execution"] = run
	putTask(store, key, task)
	call := func(action string, want int) taskExecution {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/v1/tasks/t1/execution?team=alpha", strings.NewReader(`{"action":"`+action+`","instance_id":"instance-1","process_id":"process-1"}`))
		r.SetPathValue("id", "t1")
		r.Header.Set("If-Match", taskMetaETag(t, store, key))
		r.Header.Set("X-AgentTeams-Process-ID", "process-1")
		w := httptest.NewRecorder()
		h.recovery.UpdateExecution(w, withCaller(r, caller))
		if w.Code != want {
			t.Fatalf("%s: %d %s", action, w.Code, w.Body)
		}
		var out struct{ Execution taskExecution }
		json.Unmarshal(w.Body.Bytes(), &out)
		return out.Execution
	}
	run = call("claim", 200)
	call("resume_interrupted", 409)
	call("claim", 409)
	run.Verification.Next = time.Time{}
	task["execution"] = run
	putTask(store, key, task)
	call("claim", 200)
	run = call("resume_interrupted", 200)
	if run.State != "active" || run.Verification != nil || run.Interrupted == nil || *run.Interrupted != op || run.Checkpoint.Operation != nil || len(run.Checkpoint.CompletedSteps) != 1 || run.Checkpoint.CompletedSteps[0] != "saved" {
		t.Fatalf("lost evidence or progress: %+v", run)
	}
	call("resume_interrupted", 409)
	r := httptest.NewRequest("POST", "/api/v1/tasks/t1/submit?team=alpha", strings.NewReader(`{"summary":"Existing partial work for review","status":"REVISION_NEEDED"}`))
	r.SetPathValue("id", "t1")
	r.Header.Set("X-AgentTeams-Process-ID", "process-1")
	w := httptest.NewRecorder()
	h.SubmitTask(w, withCaller(r, caller))
	if w.Code != 200 {
		t.Fatalf("partial submission: %d %s", w.Code, w.Body)
	}
}

func TestCheckpointRevalidatesReusedEvidenceAndResults(t *testing.T) {
	store := ossfake.NewMemory()
	h := NewTaskRecoveryHandler(newTaskTestHandler(t, store, teamWithRoster("alpha-team")), ServerDeps{})
	digest := strings.Repeat("a", 64)
	a := taskArtifact{Key: "teams/alpha-team/shared/tasks/t1/checkpoints/tools-" + digest + ".txt", SHA256: digest, Size: 3}
	old := &taskCheckpoint{Version: 1, Artifacts: []taskArtifact{a}}
	cp := &taskCheckpoint{Version: 2, Artifacts: []taskArtifact{a}}
	if err := h.validateCheckpoint(t.Context(), taskMetaKey, old, cp); err != nil {
		t.Fatal(err)
	}
	cp.Artifacts[0].Size++
	if h.validateCheckpoint(t.Context(), taskMetaKey, old, cp) == nil {
		t.Fatal("modified receipt accepted without checking storage")
	}
	cp.Artifacts[0] = a
	other := a
	other.Key = strings.Replace(a.Key, "/checkpoints/", "/outputs/", 1)
	old.Artifacts = append(old.Artifacts, other)
	cp.Artifacts = append(cp.Artifacts, other)
	if h.validateCheckpoint(t.Context(), taskMetaKey, old, cp) == nil {
		t.Fatal("mutable output treated as a tool receipt")
	}
	old.Artifacts, cp.Artifacts = old.Artifacts[:1], cp.Artifacts[:1]
	cp.Result = &a
	if h.validateCheckpoint(t.Context(), taskMetaKey, old, cp) == nil {
		t.Fatal("missing result accepted")
	}
	cp.Result = nil
	old.Operation = &taskOperation{ID: "call", State: "started"}
	cp.Operation = &taskOperation{ID: "call", State: "verified", Evidence: a.Key}
	if h.validateCheckpoint(t.Context(), taskMetaKey, old, cp) == nil {
		t.Fatal("missing reused operation evidence accepted")
	}
}
