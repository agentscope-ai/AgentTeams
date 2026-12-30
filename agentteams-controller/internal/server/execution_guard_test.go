package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/metrics"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func injectFailedTools(t *testing.T, runtime string, call func(*taskCheckpoint, int), save func(string, []byte) taskArtifact) *taskCheckpoint {
	t.Helper()
	cp := &taskCheckpoint{}
	for i := 1; i <= failureLimit+2; i++ {
		key := fmt.Sprintf("call-%d", i)
		evidence, _ := json.Marshal([]guardedCall{{ID: key, Name: "lookup", Args: "same-digest"}})
		cp.Version++
		cp.Operation = &taskOperation{ID: "tools:" + key, State: "started", Evidence: string(evidence)}
		if i > failureLimit {
			call(cp, 409)
			cp.Version--
			continue
		}
		call(cp, 200)
		result := map[string]any{"id": key, "status": "error", "content": "private service failure"}
		if runtime == "openclaw" {
			delete(result, "status")
			result["isError"] = true
		}
		body, _ := json.Marshal(map[string]any{"results": []any{result}})
		artifact := save(key, body)
		cp.Version++
		cp.Artifacts = append(cp.Artifacts, artifact)
		cp.CompletedSteps = append(cp.CompletedSteps, cp.Operation.ID)
		cp.Operation.State, cp.Operation.Evidence = "verified", artifact.Key
		call(cp, 200)
	}
	return cp
}

func TestExecutionGuardAcrossHarnesses(t *testing.T) {
	for _, runtime := range []string{"qwenpaw", "hermes", "deepseek-harness", "openhuman", "openclaw", "codex", "claudecode", "qoder", "antigravity", "opencode", "copaw", "qwenpaw-chatgpt", "deepseek-harness-chatgpt", "qoder-subscription", "codex-chatgpt"} {
		t.Run(runtime, func(t *testing.T) {
			runtime := service.WorkerHarnessRuntime(runtime)
			h, store, id := newExecutionRetryFixture(t)
			h.recovery.instance = func(_ context.Context, _ *authpkg.CallerIdentity) (string, string, error) {
				return "instance-1", runtime, nil
			}
			child := retryRecord(t, h, id)
			coordinationMap(child, "execution")["runtime"] = runtime
			putTask(store, retryKey(id), child)
			call := func(cp *taskCheckpoint, want int) {
				data, _ := store.GetObject(t.Context(), retryKey(id))
				payload, _ := json.Marshal(map[string]any{"action": "checkpoint", "instance_id": "instance-1", "process_id": "process-1", "checkpoint": cp})
				req := httptest.NewRequest("POST", "/execution?team=alpha", strings.NewReader(string(payload)))
				req.SetPathValue("id", id)
				req.Header.Set("If-Match", contentETag(data))
				w := httptest.NewRecorder()
				h.recovery.UpdateExecution(w, withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "worker-cr", Team: "alpha"}))
				if w.Code != want {
					t.Fatalf("checkpoint %d: %d %s", cp.Version, w.Code, w.Body.String())
				}
			}
			injectFailedTools(t, runtime, call, func(key string, data []byte) taskArtifact {
				name := strings.TrimSuffix(retryKey(id), "meta.json") + key
				if err := store.PutObject(t.Context(), name, data); err != nil {
					t.Fatal(err)
				}
				return taskArtifact{Key: name, SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), Size: int64(len(data))}
			})
			checkBlocker(t, h, id)
			next := verifyContinuation(t, h, id)
			if receipt := submitPlannedCandidate(t, h, store, next, "worker-cr", "Recovered output", "SUCCESS"); receipt == "" {
				t.Fatal("replacement failed to submit")
			}
		})
	}
}

func verifyContinuation(t *testing.T, h *TaskHandler, id string) string {
	t.Helper()
	leader := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	submission := coordinationString(retryRecord(t, h, id), "submission_id")
	var outcome struct{ ReplacementTaskID string }
	for i := 0; i < 2; i++ {
		response := rejectWithReplacement(h, leader, id, submission, "Use verified receipts and skip the prior operation")
		var got struct{ ReplacementTaskID string }
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &got) != nil || got.ReplacementTaskID == "" || i > 0 && got != outcome {
			t.Fatal(response.Code, response.Body.String())
		}
		outcome = got
	}
	if next := retryRecord(t, h, outcome.ReplacementTaskID); next["status"] != "assigned" || next["revision_of"] != id {
		t.Fatal("missing correction")
	}
	return outcome.ReplacementTaskID
}

func TestGuardAllowsChangedMethodAndSuccessfulPolls(t *testing.T) {
	op := &taskOperation{ID: "tools:1", State: "started", Evidence: `[{"id":"1","name":"lookup","arguments_sha256":"a"}]`}
	g := &executionGuard{Signature: toolSignature(op), Failures: failureLimit}
	run := taskExecution{Guard: g}
	if warn, stop := run.guardTool(&taskCheckpoint{Operation: op}); !warn || stop {
		t.Fatal("missing warning")
	}
	alt := &taskOperation{ID: "tools:2", State: "started", Evidence: `[{"id":"2","name":"lookup","arguments_sha256":"b"}]`}
	if warn, stop := run.guardTool(&taskCheckpoint{Operation: alt}); warn || stop {
		t.Fatal("alternative denied")
	}
	run.Checkpoint = &taskCheckpoint{Operation: alt}
	run.guardTool(&taskCheckpoint{Operation: &taskOperation{ID: alt.ID, State: "verified"}})
	if run.Guard != nil {
		t.Fatal("progress did not reset budget")
	}
	for _, body := range []string{`{"results":[{"id":"1","status":"success"}]}`, `{"results":[{"id":"1","status":"error","effect":"unknown"}]}`, `{"results":[{"id":"other","status":"error"}]}`} {
		if failedBatch(op, []byte(body)) {
			t.Fatal("counted unconfirmed failure", body)
		}
	}
}

func TestMatrixStopsRepeatedPendingToolWithoutClearingTask(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	f.team = "alpha-team"
	f.h.recovery.tasks = newTaskTestHandler(t, f.storage, teamWithRoster(f.team))
	root := "teams/alpha-team/shared/tasks/"
	putTask(f.storage, root+"main/meta.json", taskMeta(map[string]any{"task_id": "main", "task_kind": "main", "room_id": "!room:test"}))
	op := &taskOperation{ID: "tools:1", State: "started", Evidence: `[{"id":"call","name":"write","arguments_sha256":"input"}]`}
	key := root + "child/meta.json"
	putTask(f.storage, key, taskMeta(map[string]any{"task_id": "child", "task_kind": "execution", "room_id": "!room:test", "status": "in_progress", "assigned_to": "alice", "execution": taskExecution{Checkpoint: &taskCheckpoint{Operation: op}}}))
	before, _ := f.storage.GetObject(t.Context(), key)
	f.expect("claim", nil, 200)
	for i := 0; i < failureLimit; i++ {
		f.expect("checkpoint", &taskCheckpoint{Version: 1, Operation: op}, 409)
	}
	after, _ := f.storage.GetObject(t.Context(), key)
	saved := f.expect("claim", nil, 200)
	if string(before) != string(after) || string(saved["recovery"]) != `"deliver"` || !strings.Contains(string(saved["saved_result"]), verificationRequired) {
		t.Fatal("replayed or cleared an unknown effect")
	}
}

func TestRotatingFailedToolsCannotExtendTurnForever(t *testing.T) {
	var run taskExecution
	for i := 0; i <= consecutiveFailureLimit; i++ {
		op := &taskOperation{ID: fmt.Sprintf("tools:%d", i), State: "started", Evidence: fmt.Sprintf(`[{"id":"%d","name":"lookup","arguments_sha256":"%d"}]`, i, i)}
		cp := &taskCheckpoint{Operation: op}
		if warn, stop := run.guardTool(cp); warn || stop != (i == consecutiveFailureLimit) {
			t.Fatalf("unexpected decision on %d", i)
		}
		if i == consecutiveFailureLimit {
			break
		}
		run.Checkpoint = cp
		done := &taskCheckpoint{Operation: &taskOperation{ID: op.ID, State: "verified"}, failedBatch: true}
		run.guardTool(done)
		run.Checkpoint = done
	}
	if issue := executionProblem(run); issue == nil || issue.Attempts != consecutiveFailureLimit {
		t.Fatal(issue)
	}
}

func TestLeaderIntakeLoopRetiresImmediatelyAndCountsOnce(t *testing.T) {
	f := newMatrixExecutionFixture(t, &service.WorkerMatrixWork{Kind: "message", LeaderIntake: true})
	counter := metrics.ExecutionRecoveryEvents.WithLabelValues("hermes", "stop_message", retryExhausted)
	before := testutil.ToFloat64(counter)
	f.expect("claim", nil, 200)
	injectFailedTools(t, "hermes", func(cp *taskCheckpoint, want int) { f.expect("checkpoint", cp, want) }, func(key string, data []byte) taskArtifact { return f.artifact(key, string(data)) })
	state, _, err := f.h.store.Load(t.Context(), "runtime-alice")
	if err != nil || len(state.Pending) != 0 {
		t.Fatal("triage still queued", err)
	}
	for i := 0; i < 2; i++ {
		reply := f.expect("claim", nil, 200)
		if string(reply["recovery"]) != `"done"` || len(reply["saved_result"]) > 0 {
			t.Fatal("triage replayed or published a reply")
		}
	}
	if testutil.ToFloat64(counter)-before != 1 {
		t.Fatal("duplicate recovery counter")
	}
}

func TestMatrixGuardStopsOnlyOneMessage(t *testing.T) {
	f := newMatrixExecutionFixture(t, nil)
	f.expect("claim", nil, 200)
	injectFailedTools(t, "hermes", func(cp *taskCheckpoint, want int) {
		f.expect("checkpoint", cp, want)
	}, func(key string, data []byte) taskArtifact { return f.artifact(key, string(data)) })
	f.replace()
	saved := f.expect("claim", nil, 200)
	if string(saved["recovery"]) != `"deliver"` || !strings.Contains(string(saved["saved_result"]), matrixMessageFailure) ||
		!strings.Contains(string(saved["saved_result"]), retryExhausted) {
		t.Fatal("failed input replayed")
	}
	var run taskExecution
	json.Unmarshal(saved["execution"], &run)
	cp := run.Checkpoint
	cp.Version++
	cp.Delivery, cp.ReplyEvent = "delivered", "$failed"
	f.expect("checkpoint", cp, 200)
	_, etag, err := f.h.store.Load(t.Context(), "runtime-alice")
	if err != nil {
		t.Fatal(err)
	}
	later := service.WorkerMatrixInput{RoomID: "!room:test", EventID: "$later", Intent: "message", Input: service.WorkerMatrixContent{Sender: "@human:test", Type: "m.room.message", Content: map[string]any{"body": "later"}}}
	if _, _, err = f.h.store.Ingest(t.Context(), "runtime-alice", f.start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{later}, nil); err != nil {
		t.Fatal(err)
	}
	f.key = service.WorkerMatrixEventKey(later.RoomID, later.EventID)
	if string(f.expect("claim", nil, 200)["recovery"]) != `"resume"` {
		t.Fatal("subsequent message blocked")
	}
}
