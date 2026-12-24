package server

import (
	"encoding/json"
	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestReviewCardBackfillAndDecision(t *testing.T) {
	for _, outcome := range []string{"completed", "failed"} {
		t.Run(outcome, func(t *testing.T) { checkReviewDecision(t, outcome) })
	}
}

func checkReviewDecision(t *testing.T, outcome string) {
	for _, decision := range []string{"approved", "rejected"} {
		t.Run(decision, func(t *testing.T) {
			h, store, leader, _ := taskPlanFixture(t)
			ctx := t.Context()
			plan := planRequest()
			plan.Nodes = plan.Nodes[:1]
			plan.Nodes[0].RequireHumanApproval = true
			if w := callPlan(h, leader, plan); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			id := taskPlanExecutionID("alpha", "main", "A")
			key := "teams/alpha/shared/tasks/" + id + "/meta.json"
			sub := submitPlannedCandidate(t, h, store, id, "worker-cr", "preview")
			const mainKey = "teams/alpha/shared/tasks/main/meta.json"
			main, _ := h.coordination.read(ctx, mainKey)
			main["task_origin"] = map[string]any{"requester": "@alice:test"}
			putTask(store, mainKey, main)
			human := &v1beta1.Human{}
			human.Name, human.Namespace = "alice", "default"
			human.Status.MatrixUserID = "@alice:test"
			human.Spec.PermissionLevel = 1
			if err := h.client.Create(ctx, human); err != nil {
				t.Fatal(err)
			}
			read := func() taskNotificationIntent {
				data, _ := store.GetObject(ctx, key)
				var task struct {
					Notices map[string]taskNotificationIntent `json:"task_notifications"`
				}
				if err := json.Unmarshal(data, &task); err != nil {
					t.Fatal(err)
				}
				return task.Notices["submitted"]
			}
			first := read()
			data, err := store.GetObject(ctx, coordinationPending+first.EventID+".json")
			var d coordinationDelivery
			if err != nil || json.Unmarshal(data, &d) != nil {
				t.Fatal("no original event")
			}
			d.Status = outcome
			data, _ = json.Marshal(d)
			if err := store.PutObject(ctx, coordinationDone+first.EventID+".json", data); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var states []string
			failReceipt := true

			mx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Header.Get("Authorization") != "Bearer leader-token" {
					t.Error("wrong Matrix identity")
				}
				var content map[string]any
				if r.Method != "PUT" || json.NewDecoder(r.Body).Decode(&content) != nil {
					t.Error("invalid Matrix call")
					w.WriteHeader(400)
					return
				}
				card := coordinationMap(content, "org.agentteams.approval")
				if len(card) == 0 && strings.Contains(coordinationString(content, "body"), "MAIN_TASK_READY_TO_CLOSE") {
					// The accepted-work close prompt is plain text, not a review card.
					json.NewEncoder(w).Encode(map[string]any{"event_id": "$main-ready"})
					return
				}
				if card["context_id"] != sub || card["reply_format"] != "task_review" || card["task_id"] != id || card["runtime"] != "task" {
					t.Error("wrong card scope")
				}
				state := coordinationString(card, "status")
				if state != "pending" && failReceipt {
					failReceipt = false
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				states = append(states, state)
				json.NewEncoder(w).Encode(map[string]any{"event_id": "$" + state})
			}))
			defer mx.Close()
			h.coordination.deps.MatrixConfig.ServerURL = mx.URL
			h.coordination.http = mx.Client()
			h.recoverTaskNotifications(ctx)
			h.recoverTaskNotifications(ctx)
			c := read().ReviewCard
			if c == nil || c.EventID != "$pending" {
				t.Fatalf("pending card missing: %+v room=%v recipient=%v", first, main["room_id"], d.Event.Recipient)
			}
			watch := persistCall(t, h, leader, persistInput{Mode: "follow_up"}, 200)
			probe := persistInput{Mode: "observe", Generation: coordinationString(watch, "generation"), State: "tracking", Fingerprint: strings.Repeat("a", 64)}
			for range 3 {
				observation := persistCall(t, h, leader, probe, 200)
				if observation["delivery"] != nil || observation["nextProbe"] == nil {
					t.Fatalf("pending human decision woke Leader: %v", observation)
				}
			}
			decide := func(user *authpkg.CallerIdentity, decision, requestID, eventID, submission string, want int) {
				t.Helper()
				data, _ := json.Marshal(map[string]string{"submissionId": submission, "decision": decision, "requestId": requestID, "eventId": eventID})
				req := httptest.NewRequest("POST", "/", strings.NewReader(string(data)))
				req.SetPathValue("id", id)
				w := httptest.NewRecorder()
				h.ReviewIntervention("review-decision")(w, withCaller(req, user))
				if w.Code != want {
					t.Fatalf("expected %d, got %d: %s", want, w.Code, w.Body.String())
				}
			}
			alice := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "alice", MatrixUserID: "@alice:test"}
			decide(leader, decision, c.RequestID, c.EventID, sub, 403)
			decide(&authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "bob"}, decision, c.RequestID, c.EventID, sub, 403)
			decide(&authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "alice", MatrixUserID: "@other:test"}, decision, c.RequestID, c.EventID, sub, 403)
			decide(alice, decision, "other", c.EventID, sub, 409)
			decide(alice, decision, c.RequestID, "$other", sub, 409)
			decide(alice, decision, c.RequestID, c.EventID, "old", 409)
			decide(alice, "", c.RequestID, c.EventID, sub, 400)
			decide(alice, decision, c.RequestID, c.EventID, sub, 202)
			delivered := read().EventID
			decide(alice, decision, c.RequestID, c.EventID, sub, 202)
			opposite := map[string]string{"approved": "rejected", "rejected": "approved"}[decision]
			decide(alice, opposite, c.RequestID, c.EventID, sub, 409)
			node, _ := h.coordination.read(ctx, key)
			delete(node, "task_notifications")
			if humanReviewState(node) != decision {
				t.Fatal("decision must survive missing notifications")
			}
			// Simulate a Matrix outage after the Controller has committed the decision.
			h.recoverTaskNotifications(ctx)
			afterFailure, _ := h.coordination.read(ctx, key)
			if humanReviewState(afterFailure) != decision || read().ReviewCard.Receipt != "" {
				t.Fatal("failed UI receipt altered the decision or stopped recovery")
			}
			for range 3 {
				h.recoverTaskNotifications(ctx)
			}
			final := read()
			if final.EventID == "" || final.EventID == first.EventID || final.EventID != delivered || final.ReviewCard.EventID != c.EventID || final.ReviewCard.RequestID != c.RequestID || final.ReviewCard.Receipt != "$"+decision {
				t.Fatalf("decision not resumed: %+v", final.ReviewCard)
			}
			task, _ := h.coordination.read(ctx, key)
			if humanReviewState(task) != decision || task["status"] != "submitted" || task["submission_id"] != sub || task["task_review"] != nil {
				t.Fatal("unexpected review state")
			}
			mu.Lock()
			gotStates := strings.Join(states, ",")
			mu.Unlock()
			if gotStates != "pending,"+decision {
				t.Fatalf("duplicate or missing cards %v", gotStates)
			}
			if decision == "approved" {
				acceptPlannedCandidate(t, h, leader, id, sub)
			} else {
				body, _ := store.GetObject(ctx, key)
				var raw map[string]json.RawMessage
				json.Unmarshal(body, &raw)
				if taskReviewApproval(raw, nil) {
					t.Fatal("decline passed acceptance gate")
				}
			}
		})
	}
}
