package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
)

func TestPersistPauseKeepsWorkerDeliveryAndResumesDependencies(t *testing.T) {
	for _, reason := range []string{"expired", "budget_reached"} {
		t.Run(reason, func(t *testing.T) {
			h, store, leader, _ := taskPlanFixture(t)
			input := planRequest()
			input.Nodes = []taskPlanNode{input.Nodes[0], {ID: "C", AssignedTo: "second-cr", Spec: "verify A", DependsOn: []string{"A"}}}
			if w := callPlan(h, leader, input); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			const prefix = "teams/alpha/shared/tasks/"
			const key = prefix + "main/meta.json"
			var notices atomic.Int32
			mx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "persist-pause-") {
					notices.Add(1)
					var content map[string]any
					_ = json.NewDecoder(r.Body).Decode(&content)
					want := map[string]string{"expired": "截止时间", "budget_reached": "预算 100 Token"}[reason]
					if !strings.Contains(coordinationString(content, "body"), want) {
						t.Error(content)
					}
				}
				fmt.Fprint(w, `{"event_id":"$pause"}`)
			}))
			defer mx.Close()
			h.coordination.deps.MatrixConfig.ServerURL = mx.URL
			id := taskPlanExecutionID("alpha", "main", "A")
			nextKey := prefix + taskPlanExecutionID("alpha", "main", "C") + "/meta.json"
			submitPlannedAfterBegin(t, h, store, id, "worker-cr", "deliver while paused", true, func() {
				task, _ := h.coordination.read(t.Context(), key)
				watch := map[string]any{"mode": "follow_up", "goal": "verify", "generation": "watch", "state": "tracking"}
				if reason == "expired" {
					watch["deadline"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
				} else {
					watch["state"], watch["tokensUsed"], watch["maxTokens"] = reason, 105, 100
				}
				task["persist"] = watch
				putTask(store, key, task)
			})
			h.recoverTaskNotifications(t.Context())
			h.recoverTaskNotifications(t.Context())
			main, _ := h.coordination.read(t.Context(), key)
			next, _ := h.coordination.read(t.Context(), nextKey)
			view := publicTaskResource("main", "alpha", main)
			if view.Status != "paused" || view.Persist["state"] != reason || notices.Load() != 1 || next["status"] != "planned" || view.Nodes[0].Status != "completed" {
				t.Fatalf("status=%s reason=%v notices=%d next=%v nodes=%v", view.Status, view.Persist, notices.Load(), next["status"], view.Nodes)
			}
			if reason == "expired" {
				end := time.Now().Add(time.Hour)
				persistCall(t, h, leader, persistInput{Mode: "off", Generation: "watch"}, 409)
				persistCall(t, h, leader, persistInput{Mode: "follow_up", Generation: "stale", Deadline: &end}, 409)
				persistCall(t, h, leader, persistInput{Mode: "follow_up", Deadline: &end}, 200)
			} else {
				if err := corev1.AddToScheme(h.client.Scheme()); err != nil {
					t.Fatal(err)
				}
				saveTraceBackend(t, h, mx.URL)
				limit := int64(105)
				persistCall(t, h, leader, persistInput{Mode: "follow_up", MaxTokens: &limit}, 409)
				limit = 200
				persistCall(t, h, leader, persistInput{Mode: "follow_up", MaxTokens: &limit}, 200)
			}
			next, _ = h.coordination.read(t.Context(), nextKey)
			if next["status"] != "assigned" {
				t.Fatal("resume missed dependency", next)
			}
		})
	}
}
