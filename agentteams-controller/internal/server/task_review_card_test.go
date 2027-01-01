package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestReviewCardBackfillAndDecision(t *testing.T) {
	for _, outcome := range []string{"completed", "failed"} {
		t.Run(outcome, func(t *testing.T) { checkReviewDecision(t, outcome, false) })
	}
}

// Force two handlers to read the same ETag. The other decision commits
// between this handler's read and conditional write, without timing sleeps.
type competingReviewStore struct {
	*ossfake.Memory
	beforeWrite func()
}

func (s *competingReviewStore) PutObjectIfMatchStrict(ctx context.Context, key string, data []byte, etag string) error {
	if run := s.beforeWrite; run != nil {
		s.beforeWrite = nil
		run()
	}
	return s.Memory.PutObjectIfMatchStrict(ctx, key, data, etag)
}

func TestSharedCoordinatorReview(t *testing.T) {
	checkReviewDecision(t, "completed", true)
}

func checkReviewDecision(t *testing.T, outcome string, shared bool) {
	for _, decision := range []string{"approved", "rejected"} {
		t.Run(decision, func(t *testing.T) {
			h, store, leader, planMatrix := taskPlanFixture(t)
			if shared {
				h.coordination.deps.MatrixClient = &revocationMatrix{leaderIntakeMatrix: &leaderIntakeMatrix{planMatrix}}
			}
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
			if shared {
				var team v1beta1.Team
				if err := h.client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "alpha"}, &team); err != nil {
					t.Fatal(err)
				}
				team.Status.TeamRoomID = "!team:test"
				team.Spec.Admin = &v1beta1.TeamAdminSpec{Name: "alice"}
				team.Spec.HumanMembers = []v1beta1.TeamMemberSpec{{Name: "bob", Role: "coordinator"}}
				if err := h.client.Update(ctx, &team); err != nil {
					t.Fatal(err)
				}
				bob := coordinatorHuman("bob")
				if err := h.client.Create(ctx, &bob); err != nil {
					t.Fatal(err)
				}
				main["requester"], main["source_room_id"] = "@bob:test", "!team:test"
				main["task_origin"] = map[string]any{"authorization": "team_coordinator", "requester": "@bob:test",
					"room_id": "!team:test", "event_id": "$source", "leader_name": "lead-cr", "dispatch_agent": "lead-cr"}
			}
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
				if card["context_id"] != sub || card["reply_format"] != "task_review" || card["task_id"] != id || card["runtime"] != "task" {
					t.Error("wrong card scope")
				}
				if shared {
					ids, _ := coordinationMap(content, "m.mentions")["user_ids"].([]any)
					if len(ids) != 2 || ids[0] != "@bob:test" || ids[1] != "@alice:test" {
						t.Error("missing shared Matrix audience")
					}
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
			firstActor, secondActor := alice, alice
			if shared {
				bob := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "bob", MatrixUserID: "@bob:test", Teams: []string{"alpha"}}
				if decision == "approved" {
					firstActor = bob
				} else {
					secondActor = bob
				}
			}
			opposite := map[string]string{"approved": "rejected", "rejected": "approved"}[decision]
			if shared {
				competing := &competingReviewStore{Memory: store, beforeWrite: func() {
					decide(firstActor, decision, c.RequestID, c.EventID, sub, 202)
				}}
				h.oss = competing
				decide(secondActor, opposite, c.RequestID, c.EventID, sub, 409)
				h.oss = store
				if competing.beforeWrite != nil {
					t.Fatal("did not reach conditional write")
				}
			} else {
				decide(firstActor, decision, c.RequestID, c.EventID, sub, 202)
			}
			delivered := read().EventID
			decide(secondActor, decision, c.RequestID, c.EventID, sub, 202)
			decide(secondActor, opposite, c.RequestID, c.EventID, sub, 409)
			if shared {
				var team v1beta1.Team
				if err := h.client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "alpha"}, &team); err != nil {
					t.Fatal(err)
				}
				if firstActor.Username == "alice" {
					team.Spec.Admin = nil
				} else {
					team.Spec.HumanMembers = nil
				}
				if err := h.client.Update(ctx, &team); err != nil {
					t.Fatal(err)
				}
				decide(firstActor, decision, c.RequestID, c.EventID, sub, 403)
				decide(secondActor, decision, c.RequestID, c.EventID, sub, 202)
			}
			node, _ := h.coordination.read(ctx, key)
			record, err := ensureReviewRequest(node)
			if err != nil || record["resolvedActor"] != "human:"+firstActor.Username || record["resolvedMatrixUserId"] != firstActor.MatrixUserID {
				t.Fatal("the first actor was overwritten")
			}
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
			defer mu.Unlock()
			if strings.Join(states, ",") != "pending,"+decision {
				t.Fatalf("duplicate or missing cards %v", states)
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
