package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

func TestCombinedReviewReply(t *testing.T) {
	for _, scenario := range []string{"approval", "blocked", "revision", "lostAck", "lostCheckpoint"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			h, store, leader, _ := taskPlanFixture(t)
			var visible, internal atomic.Int32
			var lock sync.Mutex
			seen := map[string]string{}
			var dropped atomic.Bool
			var captured map[string]any
			mx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				control := strings.Contains(r.URL.Path, "/send/org.agentteams.coordination/")
				if control {
					internal.Add(1)
				} else {
					lock.Lock()
					defer lock.Unlock()
					var c map[string]any
					json.NewDecoder(r.Body).Decode(&c)
					if seen[r.URL.Path] == "" {
						captured = c
						seen[r.URL.Path] = fmt.Sprintf("$event%d", visible.Add(1))
						if scenario == "lostAck" && strings.HasPrefix(coordinationString(c, "body"), "Candidate ") && !dropped.Swap(true) {
							w.WriteHeader(503)
							return
						}
					}
					json.NewEncoder(w).Encode(map[string]string{"event_id": seen[r.URL.Path]})
					return
				}
				w.Write([]byte(`{"event_id":"$ok"}`))
			}))
			defer mx.Close()
			h.coordination.deps.MatrixConfig.ServerURL = mx.URL
			plan := planRequest()
			plan.Nodes = plan.Nodes[:2]
			plan.Nodes[1].DependsOn = []string{"A"}
			plan.Nodes[0].RequireHumanApproval = scenario == "approval"
			plan.Overview = "Analyze the request"
			if w := callPlan(h, leader, plan); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			a, b := taskPlanExecutionID("alpha", "main", "A"), taskPlanExecutionID("alpha", "main", "B")
			get := func(id string) map[string]any {
				x, _ := h.coordination.read(ctx, "teams/alpha/shared/tasks/"+id+"/meta.json")
				return x
			}
			key := func(id, kind string) string {
				return coordinationPending + coordinationString(coordinationMap(coordinationMap(get(id), "task_notifications"), kind), "event_id") + ".json"
			}
			step := func(id, kind string) bool {
				k := key(id, kind)
				h.coordination.step(ctx, k)
				raw, _ := store.GetObject(ctx, k)
				var d coordinationDelivery
				json.Unmarshal(raw, &d)
				return d.MatrixEventID != ""
			}
			restart := func() {
				next := NewTaskHandler(h.client, "default", store)
				next.coordination = NewCoordinationHandler(h.coordination.deps)
				next.coordination.taskNotifications = next
				next.recovery = NewTaskRecoveryHandler(next, ServerDeps{})
				next.recovery.instance = h.recovery.instance
				h = next
				for range 3 {
					h.recoverTaskNotifications(ctx)
				}
			}
			initial := step(a, "assigned")
			t.Logf("first assignment delivered=%v visible=%d internal=%d", initial, visible.Load(), internal.Load())
			if !initial {
				t.Fatal("missing assignment")
			}

			status := map[string]string{"approval": "SUCCESS_WITH_NOTES", "blocked": "BLOCKED", "revision": "REVISION_NEEDED", "lostAck": "BLOCKED", "lostCheckpoint": "BLOCKED"}[scenario]
			summary := "Candidate " + scenario + " <A&B>"
			runWorkerSubmission(t, h, store, a, "worker-cr", false, func(json.RawMessage) (string, string, taskSubmitRequest) {
				return "output.txt", "Analysis finished", taskSubmitRequest{Summary: summary, Status: status}
			})
			restart()
			if key(a, "submitted") != coordinationPending+".json" {
				t.Fatal("premature delivery")
			}
			v, i := visible.Load(), internal.Load()
			caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "worker-cr", Team: "alpha"}
			{
				id := a

				key := "teams/alpha/shared/tasks/" + id + "/meta.json"
				update := func(action string, cp *taskCheckpoint) *taskCheckpoint {
					raw, err := store.GetObject(t.Context(), key)
					if err != nil {
						t.Fatal(err)
					}
					data, _ := json.Marshal(map[string]any{"action": action, "process_id": "process-1", "instance_id": "instance-1", "checkpoint": cp})
					r := httptest.NewRequest(http.MethodPost, "/execution", strings.NewReader(string(data)))
					r.SetPathValue("id", id)
					r.Header.Set("X-AgentTeams-Review-Reply", "matrix-v1")
					r.Header.Set("X-AgentTeams-Reply-Scope", "device-v1")
					r.Header.Set("If-Match", contentETag(raw))
					w := httptest.NewRecorder()
					h.recovery.UpdateExecution(w, withCaller(r, caller))
					if scenario == "lostAck" && w.Code == 503 {
						return nil
					}
					if w.Code != 200 {
						t.Fatalf("%s: %d %s", action, w.Code, w.Body.String())
					}
					var result struct {
						Execution taskExecution `json:"execution"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
						t.Fatal(err)
					}
					return result.Execution.Checkpoint
				}
				cp := update("claim", nil)
				if scenario != "lostAck" && (cp == nil || cp.Delivery != "delivered") {
					t.Fatalf("expected committed checkpoint: %+v", cp)
				}
			}
			restart()
			if scenario == "lostAck" {
				if step(a, "submitted") || !dropped.Load() {
					t.Fatal("503 not injected")
				}
				restart()
				k := key(a, "submitted")
				raw, _ := store.GetObject(ctx, k)
				var retry coordinationDelivery
				json.Unmarshal(raw, &retry)
				retry.NextAttempt = time.Time{}
				raw, _ = json.Marshal(retry)
				store.PutObject(ctx, k, raw)
			}
			if !step(a, "submitted") || get(b)["status"] == "assigned" {
				t.Fatal("delivery or dependency")
			}
			if scenario == "approval" && humanReviewState(get(a)) != "pending" {
				t.Fatal("approval")
			}
			restart()
			step(a, "submitted")
			t.Logf("visible=%d internal=%d", visible.Load()-v, internal.Load()-i)
			if visible.Load()-v+internal.Load()-i != 1 {
				t.Fatal("duplicate or missing")
			}
			if internal.Load() != i || visible.Load() != v+1 {
				t.Fatal("expected one chat")
			}
			ev := coordinationString(coordinationMap(coordinationMap(get(a), "task_notifications"), "submitted"), "event_id")
			req := httptest.NewRequest("GET", "/receipt", nil)
			req.SetPathValue("id", ev)
			rec := httptest.NewRecorder()
			h.coordination.GetEvent(rec, withCaller(req, leader))
			if rec.Code != 200 {
				t.Fatal(rec.Body.String())
			}
			var receipt map[string]any
			json.Unmarshal(rec.Body.Bytes(), &receipt)
			recipient := coordinationString(receipt, "recipient")
			if captured["body"] != summary+"\n"+recipient+" 请复核。" || !strings.Contains(coordinationString(captured, "formatted_body"), "&lt;A&amp;B&gt;") {
				t.Fatal(captured["body"])
			}
			m := service.WorkerMatrixStore{Storage: store}
			_, _, err := m.Start(ctx, "lead-runtime", service.WorkerStart{InstanceID: "instance", ProcessID: "process", Runtime: "qwenpaw"}, "")
			if err != nil {
				t.Fatal(err)
			}
			native := fmt.Sprintf("$event%d", visible.Load())
			cp := coordinationMap(coordinationMap(get(a), "execution"), "checkpoint")
			if cp["delivery"] != "delivered" || cp["reply_event"] != native {
				t.Fatalf("missing checkpoint %v", cp)
			}
			if scenario == "lostCheckpoint" {
				// Recreate the durable crash window after the outbox commit and before
				// the task checkpoint update. Recovery must use the receipt, not send.
				child := get(a)
				cp["delivery"] = "pending"
				delete(cp, "reply_event")
				cp["version"] = cp["version"].(float64) - 1
				coordinationMap(child, "execution")["checkpoint"] = cp
				path := "teams/alpha/shared/tasks/" + a + "/meta.json"
				putTask(store, path, child)
				restart()
				raw, _ := json.Marshal(child["execution"])
				var run taskExecution
				if err := json.Unmarshal(raw, &run); err != nil {
					t.Fatal(err)
				}
				_, _, restored, ok := h.publishCombinedReview(ctx, path, run)
				if !ok || restored.Checkpoint.ReplyEvent != native {
					t.Fatal("receipt not recovered")
				}
			}
			restart()
			step(a, "submitted")
			if visible.Load() != v+1 || internal.Load() != i {
				t.Fatal("second send after checkpoint")
			}

			for _, id := range []string{"$wrong", native} {
				body, _ := json.Marshal(map[string]string{"action": "begin", "native_event_id": id, "process_id": "process"})
				req = httptest.NewRequest("POST", "/phase", strings.NewReader(string(body)))
				req.SetPathValue("id", ev)
				req.Header.Set("X-AgentTeams-Process-ID", "process")
				rec = httptest.NewRecorder()
				h.coordination.NativePhase(rec, withCaller(req, leader))
				if id == native && (rec.Code != 200 || !strings.Contains(rec.Body.String(), `"active":true`)) || id != native && rec.Code != 409 {
					t.Fatal(id, rec.Code, rec.Body.String())
				}
			}
			if scenario == "approval" {
				sub := coordinationString(get(a), "submission_id")
				payload, _ := json.Marshal(map[string]string{"submissionId": sub})
				req := httptest.NewRequest("POST", "/", strings.NewReader(string(payload)))
				req.SetPathValue("id", a)
				w := httptest.NewRecorder()
				h.ReviewIntervention("approve")(w, withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "alice"}))
				if w.Code != 202 {
					t.Fatalf("approval %d %s", w.Code, w.Body.String())
				}
				acceptPlannedCandidate(t, h, leader, a, sub)
				if get(b)["status"] != "assigned" {
					t.Fatal("dependency not released")
				}
				submitPlannedCandidate(t, h, store, b, "second-cr", "QA completed")
				completed := callTaskCompleteWithOutputs(t, h, leader, "QA verified")
				if completed.Code != 200 || get("main")["status"] != "completed" {
					t.Fatalf("completion %d %s", completed.Code, completed.Body.String())
				}
			}
		})
	}
}

func TestReviewMessageKeepsAuthorAndCanonicalMention(t *testing.T) {
	e := coordinationEvent{Protocol: "task/v1", Kind: "task_submitted", Recipient: "@lead:test", Actor: "@worker:test"}
	for _, example := range []struct{ summary, handoff, want string }{
		{"复测通过。", "请确认是否结单。", "复测通过。\n@lead:test 请确认是否结单。"},
		{"复测通过。@lead，请复核。", "", "复测通过。@lead，请复核。"},
		{"复测通过。", "@lead:test 请确认。", "复测通过。\n@lead:test 请确认。"},
		{"复测通过。请确认。", "请确认。", "复测通过。请确认。\n@lead:test"},
		{"@lead-dev 报告 <tag>", "", "@lead-dev 报告 <tag>\n@lead:test 请复核。"},
	} {
		c := reviewMessage(e, example.summary, example.handoff)
		html := coordinationString(c, "formatted_body")
		ids := coordinationMap(c, "m.mentions")["user_ids"].([]string)
		if c["body"] != example.want || strings.Contains(html, "<tag>") || strings.Count(html, "<a href=") != 1 || len(ids) != 1 || ids[0] != e.Recipient {
			t.Fatal(c)
		}
	}
}
