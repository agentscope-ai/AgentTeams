package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
)

func TestPersistDeadline(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	end := time.Now().Add(-time.Hour)
	cfg := persistInput{Mode: "follow_up", Goal: "verify", Deadline: &end}
	persistCall(t, h, leader, cfg, 400)
	end = time.Now().Add(time.Hour)
	watch := persistCall(t, h, leader, cfg, 200)
	gen := coordinationString(watch, "generation")
	if !persistStopped(watch, end) || persistStopped(watch, end.Add(-time.Second)) {
		t.Fatal("deadline boundary")
	}
	cfg.Deadline = nil
	if persistCall(t, h, leader, cfg, 200)["generation"] != gen {
		t.Fatal("retry removed deadline")
	}
	const key = "teams/alpha/shared/tasks/main/meta.json"
	task, _ := h.coordination.read(t.Context(), key)
	coordinationMap(task, "persist")["deadline"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	putTask(store, key, task)
	if persistView(task)["state"] != "expired" || persistRunnable(task) {
		t.Fatal("expired task scheduled")
	}
	persistCall(t, h, leader, persistInput{Mode: "observe", Generation: gen, Fingerprint: strings.Repeat("a", 64), State: "checking"}, 409)
	persistCall(t, h, leader, persistInput{Mode: "off"}, 200)
	after, _ := h.coordination.read(t.Context(), key)
	if after["status"] != task["status"] || after["persist"] != nil {
		t.Fatal("expiry or off changed task lifecycle")
	}
}

func TestPersistReportedBudget(t *testing.T) {
	h, _, leader, _ := taskPlanFixture(t)
	if err := corev1.AddToScheme(h.client.Scheme()); err != nil {
		t.Fatal(err)
	}
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	limit := int64(0)
	cfg := persistInput{Mode: "follow_up", Goal: "verify", MaxTokens: &limit}
	persistCall(t, h, leader, cfg, 400)
	limit = 100
	persistCall(t, h, leader, cfg, 409)
	id := strings.Repeat("a", 32)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/traces"):
			if !strings.Contains(r.URL.Query().Get("filter"), "main_task:main") || r.URL.Query().Get("fromTimestamp") == "" {
				t.Error("missing scope")
			}
			fmt.Fprintf(w, `{"data":[{"id":"%s","userId":"lead-runtime","tags":["agentteams","main_task:main","team:alpha"]}],"meta":{"totalPages":1}}`, id)
		case strings.HasSuffix(r.URL.Path, "/metrics"):
			fmt.Fprintf(w, `{"data":[{"traceId":"%s","type":"GENERATION","count_count":1,"sum_totalTokens":100,"min_totalTokens":100}]}`, id)
		default:
			t.Error(r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	saveTraceBackend(t, h, backend.URL)
	gen := coordinationString(persistCall(t, h, leader, cfg, 200), "generation")
	obs := persistInput{Mode: "observe", Generation: gen, State: "tracking", Fingerprint: strings.Repeat("b", 64)}
	watch := persistCall(t, h, leader, obs, 200)
	if watch["state"] != "budget_reached" || watch["tokensUsed"] != float64(100) || watch["delivery"] != nil {
		t.Fatal(watch)
	}
	persistCall(t, h, leader, obs, 409)
	persistCall(t, h, leader, persistInput{Mode: "off"}, 200)
}

func TestPersistPartialAndDelayedUsage(t *testing.T) {
	watch := map[string]any{"maxTokens": float64(50)}
	applyPersistUsage(watch, nil)
	if watch["state"] != "tracking" {
		t.Fatal("first wake")
	}
	watch["lastWake"] = "earlier"
	applyPersistUsage(watch, nil)
	if watch["state"] != "usage_unavailable" {
		t.Fatal("unreported wake")
	}
	row := map[string]any{"type": "GENERATION", "sum_totalTokens": float64(30)}
	applyPersistUsage(watch, []map[string]any{row})
	if watch["state"] != "usage_unavailable" {
		t.Fatal("missing usage")
	}
	row["min_totalTokens"] = float64(10)
	applyPersistUsage(watch, []map[string]any{row, {"type": "TOOL", "sum_totalTokens": float64(30)}})
	if watch["state"] != "tracking" || watch["tokensUsed"] != float64(30) {
		t.Fatal(watch)
	}
	applyPersistUsage(watch, []map[string]any{row})
	if watch["state"] != "usage_unavailable" {
		t.Fatal("stale counter")
	}
}
