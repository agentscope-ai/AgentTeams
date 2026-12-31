package server

import (
	"encoding/json"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestContinuationAcceptsSavedReplyWithoutExtraNotice(t *testing.T) {
	h, _, _, _ := taskPlanFixture(t)
	e := coordinationEvent{Protocol: "task/v1", Kind: "task_assigned", ActorRole: authpkg.RoleTeamLeader, MainTaskID: "main", Actor: "@lead:test", ActorName: "lead-cr", RoomID: "!planned:test"}
	child := map[string]any{"continuation_id": "round", "continuation_run": "turn"}
	mx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("duplicate continuation notice")
		}
		w.Write([]byte(`{"chunk":[{"type":"m.room.message","sender":"@lead:test","event_id":"$reply","content":{"msgtype":"m.text","org.agentteams.progress_only":true,"org.agentteams.run_id":"turn","org.agentteams.reply_txn":"matrix-reply:txn","m.relates_to":{"m.in_reply_to":{"event_id":"$source"}}}}]}`))
	}))
	defer mx.Close()
	h.coordination.deps.MatrixConfig.ServerURL = mx.URL
	if !h.coordination.continuationAnnounced(t.Context(), e, nil, child, time.Now()) {
		t.Fatal("durable reply ignored")
	}
	child["continuation_run"] = "different"
	if !h.coordination.continuationAnnounced(t.Context(), e, nil, child, time.Now().Add(-time.Minute)) {
		t.Fatal("missing timeout fallback")
	}
	e.Kind, e.Recipient, e.RecipientRuntime = "main_task_ready", e.Actor, "codex"
	if (coordinationDelivery{}).notificationEventType(e) != "org.agentteams.coordination" {
		t.Fatal("unexpected visible self-mention")
	}
}

func TestContinuationFollowsLeaderReply(t *testing.T) {
	h, _, _, _ := taskPlanFixture(t)
	e := coordinationEvent{Kind: "task_assigned", ActorRole: authpkg.RoleTeamLeader, MainTaskID: "main", Actor: "@lead:test", ActorName: "lead-cr", RoomID: "!planned:test", RecipientName: "writer", TaskID: "child", ID: "delivery"}
	child := map[string]any{"continuation_id": "round"}
	main := map[string]any{"task_plan_amendments": map[string]any{"round": map[string]any{"run_id": "turn"}}}
	for _, tc := range []struct {
		name, sender, run        string
		progress, expired, allow bool
	}{
		{"preview", "@lead:test", "turn", true, false, false},
		{"different run", "@lead:test", "other", false, false, false},
		{"wrong actor", "@other:test", "turn", false, false, false},
		{"final", "@lead:test", "turn", false, false, true},
		{"timeout", "@lead:test", "other", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := false
			mx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					json.NewEncoder(w).Encode(map[string]any{"chunk": []any{map[string]any{"type": "m.room.message", "event_id": "$final", "sender": tc.sender, "content": map[string]any{"msgtype": "m.text", "org.agentteams.progress_only": tc.progress, "org.agentteams.run_id": tc.run}}}})
					return
				}
				sent = true
				w.Write([]byte(`{"event_id":"$notice"}`))
			}))
			defer mx.Close()
			h.coordination.deps.MatrixConfig.ServerURL = mx.URL
			created := time.Now()
			if tc.expired {
				created = created.Add(-time.Minute)
			}
			if ok := h.coordination.continuationAnnounced(t.Context(), e, main, child, created); ok != tc.allow || sent {
				t.Fatalf("allow=%v sent=%v", ok, sent)
			}
		})
	}
}

// Exercise the Matrix sender, not just the predicate. A continuation can
// fan out to several recipients while the Leader's reply is streaming.
func TestParallelContinuationRoomMessages(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var deliveries []coordinationDelivery
	for _, step := range []string{"A", "B"} {
		key := "teams/alpha/shared/tasks/" + taskPlanExecutionID("alpha", "main", step) + "/meta.json"
		data, err := store.GetObject(t.Context(), key)
		var child map[string]any
		if err != nil || json.Unmarshal(data, &child) != nil {
			t.Fatal("missing child")
		}
		child["continuation_id"], child["continuation_run"] = "round", "turn"
		putTask(store, key, child)
		eventID := coordinationString(coordinationMap(coordinationMap(child, "task_notifications"), "assigned"), "event_id")
		data, err = store.GetObject(t.Context(), coordinationPending+eventID+".json")
		var d coordinationDelivery
		if err != nil || json.Unmarshal(data, &d) != nil {
			t.Fatal("missing assignment")
		}
		deliveries = append(deliveries, d)
	}
	var messages []string
	streaming := true
	mx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			content := map[string]any{"msgtype": "m.text", "org.agentteams.progress_only": true, "org.agentteams.streaming": streaming, "org.agentteams.run_id": "turn", "org.agentteams.reply_txn": "matrix-reply:txn", "m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": "$source"}}}
			json.NewEncoder(w).Encode(map[string]any{"chunk": []any{map[string]any{"type": "m.room.message", "sender": "@lead:test", "event_id": "$reply", "content": content}}})
			return
		}
		var msg map[string]any
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Error(err)
		}
		messages = append(messages, coordinationString(msg, "body"))
		w.Write([]byte(`{"event_id":"$mention"}`))
	}))
	defer mx.Close()
	h.coordination.deps.MatrixConfig.ServerURL = mx.URL
	send := func() {
		for i := range deliveries {
			h.coordination.advance(t.Context(), &deliveries[i], func() error { return nil })
		}
	}
	send()
	if len(messages) != 0 {
		t.Fatalf("sent during preview: %v", messages)
	}
	streaming = false
	send()
	send()
	if len(messages) != 2 || !strings.HasPrefix(messages[0], "@worker:test ") || !strings.HasPrefix(messages[1], "@second:test ") {
		t.Fatalf("messages=%v errors=%q %q", messages, deliveries[0].Error, deliveries[1].Error)
	}
}
