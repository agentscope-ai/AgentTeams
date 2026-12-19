package server

import (
	"encoding/json"
	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestReviewCardRequiresBoundAnswer(t *testing.T) {
	card := taskReviewCard{EventID: "$card", RequestID: "review-1", Submission: "v1", Agent: "@leader:test", Requester: "@alice:test"}
	a := map[string]any{"actor": card.Requester, "answer": "approved", "agent_id": card.Agent, "kind": "tool_approval", "confirmation_id": card.RequestID, "context_id": card.Submission}
	e := reviewMatrixEvent{ID: "$tap", Sender: card.Requester, Type: "m.room.message", Content: map[string]any{"body": "确认，可以", "m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": "$card"}}}}
	if card.answer(e) != "" {
		t.Fatal("plain reply authorized")
	}
	e.Content["com.agentteams.answer"] = a
	if card.answer(e) != "approved" {
		t.Fatal("valid iOS approval ignored")
	}
	for k, v := range a {
		a[k] = "wrong"
		if card.answer(e) != "" {
			t.Fatalf("accepted different %s", k)
		}
		a[k] = v
	}
	e.Sender = "@other:test"
	if card.answer(e) != "" {
		t.Fatal("accepted other sender")
	}
	e.Sender = card.Requester
	e.Content["m.relates_to"] = map[string]any{"rel_type": "m.reference", "event_id": "$old"}
	if card.answer(e) != "" {
		t.Fatal("accepted different card")
	}
	e.Content["m.relates_to"] = map[string]any{"rel_type": "m.reference", "event_id": "$card"}
	if card.answer(e) != "approved" {
		t.Fatal("valid reference ignored")
	}
}

func TestReviewCardBackfillAndDecision(t *testing.T) {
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
			d.Status = "completed"
			data, _ = json.Marshal(d)
			if err := store.PutObject(ctx, coordinationDone+first.EventID+".json", data); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var states []string
			var events []reviewMatrixEvent
			mx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Header.Get("Authorization") != "Bearer leader-token" {
					t.Error("wrong Matrix identity")
				}
				if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/messages") {
					json.NewEncoder(w).Encode(map[string]any{"chunk": events})
					return
				}
				var content map[string]any
				if r.Method != "PUT" || json.NewDecoder(r.Body).Decode(&content) != nil {
					t.Error("invalid Matrix call")
					w.WriteHeader(400)
					return
				}
				card := coordinationMap(content, "org.agentteams.approval")
				if card["context_id"] != sub || card["reply_format"] != "com.agentteams.answer" || card["runtime"] != "task" {
					t.Error("wrong card scope")
				}
				state := coordinationString(card, "status")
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
			mu.Lock()
			events = []reviewMatrixEvent{{ID: "$tap", Type: "m.room.message", Sender: "@alice:test", Content: map[string]any{
				"m.relates_to":          map[string]any{"m.in_reply_to": map[string]any{"event_id": c.EventID}},
				"com.agentteams.answer": map[string]any{"actor": "@alice:test", "agent_id": "@lead:test", "confirmation_id": c.RequestID, "context_id": sub, "kind": "tool_approval", "answer": decision},
			}}}
			mu.Unlock()
			for range 3 {
				h.recoverTaskNotifications(ctx)
			}
			final := read()
			if final.EventID == "" || final.EventID == first.EventID || final.ReviewCard.AnswerID != "$tap" || final.ReviewCard.Receipt != "$"+decision {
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
