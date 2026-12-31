package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLeaderSelfCheckUsesInternalWake(t *testing.T) {
	e := coordinationEvent{Kind: "main_task_ready", Protocol: "task/v1", Actor: "@lead:test", Recipient: "@lead:test", RecipientRuntime: "codex"}
	if (coordinationDelivery{}).notificationEventType(e) != "org.agentteams.coordination" {
		t.Fatal("unexpected visible self-mention")
	}
}

// Use the real amend, reconciliation and Matrix send paths. A lost PUT
// response must replay the same room update, never the assignments.
func TestParallelContinuationRoomMessages(t *testing.T) {
	for _, name := range []string{"normal", "lost response", "failed send"} {
		t.Run(name, func(t *testing.T) {
			h, store, leader, _ := taskPlanFixture(t)
			initial := planRequest()
			initial.Nodes = initial.Nodes[:1]
			if w := callPlan(h, leader, initial); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			submitPlannedCandidate(t, h, store, taskPlanExecutionID("alpha", "main", "A"), "worker-cr", "Completed first stage")
			input := taskAmendRequest{Note: "我会同步调整界面和接口。", Spec: "Internal details", ReplacementNodes: []taskPlanNode{
				{ID: "web", Title: "Web", AssignedTo: "worker-cr", Spec: "Update UI", DependsOn: []string{}},
				{ID: "core", Title: "Core", AssignedTo: "second-cr", Spec: "Update API", DependsOn: []string{}},
			}}
			var messages []string
			seen := map[string]bool{}
			attempts := 0
			mx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "PUT" {
					t.Errorf("unexpected history lookup: %s", r.Method)
					w.WriteHeader(400)
					return
				}
				var msg map[string]any
				if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
					t.Error(err)
				}
				body := coordinationString(msg, "body")
				if body == input.Note {
					attempts++
					if name == "failed send" && attempts == 1 {
						w.WriteHeader(503)
						return
					}
				}
				if !seen[r.URL.Path] {
					messages = append(messages, body)
					seen[r.URL.Path] = true
				}
				if name == "lost response" && body == input.Note && attempts == 1 {
					w.WriteHeader(503)
					return
				}
				w.Write([]byte(`{"event_id":"$sent"}`))
			}))
			defer mx.Close()
			h.coordination.deps.MatrixConfig.ServerURL = mx.URL
			var response struct {
				CorrectionID string `json:"correctionId"`
			}
			if w := callMainAmend(h, leader, input); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil {
				t.Fatal(w.Body.String())
			}
			if name != "failed send" && (len(messages) != 1 || messages[0] != input.Note) {
				t.Fatalf("missing single explanation before fan-out: %v", messages)
			}
			var deliveries []coordinationDelivery
			for _, step := range []string{"web", "core"} {
				id := reworkExecutionID(response.CorrectionID, step)
				data, err := store.GetObject(t.Context(), "teams/alpha/shared/tasks/"+id+"/meta.json")
				var child map[string]any
				if err != nil || json.Unmarshal(data, &child) != nil || child["status"] != "assigned" {
					t.Fatalf("assignment did not proceed: %s %v", id, err)
				}
				eventID := coordinationString(coordinationMap(coordinationMap(child, "task_notifications"), "assigned"), "event_id")
				data, err = store.GetObject(t.Context(), coordinationPending+eventID+".json")
				var d coordinationDelivery
				if err != nil || json.Unmarshal(data, &d) != nil {
					t.Fatal("missing assignment")
				}
				deliveries = append(deliveries, d)
			}
			for range 2 {
				for i := range deliveries {
					h.coordination.advance(t.Context(), &deliveries[i], func() error { return nil })
				}
				if w := callMainAmend(h, leader, input); w.Code != 200 {
					t.Fatal(w.Body.String())
				}

			}
			want := 1
			if name != "normal" {
				want++
			}
			if attempts != want || len(messages) != 3 || messages[0] != input.Note || !strings.HasPrefix(messages[1], "@worker:test ") || !strings.HasPrefix(messages[2], "@second:test ") {
				t.Fatalf("messages=%v note attempts=%d", messages, attempts)
			}
		})
	}
}
