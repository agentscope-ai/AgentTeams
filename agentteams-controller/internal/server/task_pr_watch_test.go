package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPRWatchTeamScopedComparison(t *testing.T) {
	t.Setenv("AGENTTEAMS_PR_WATCH_ROUTES", `{"*":{"org/repo":"public"},"alpha":{"org/private":"private"}}`)
	rows := map[string]any{
		"get":          map[string]any{"head": map[string]any{"sha": "v1"}, "state": "open", "draft": true, "mergeable_state": "blocked"},
		"get_comments": []any{}, "get_reviews": []any{},
		"get_review_comments": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "review_threads": []any{}},
		"get_check_runs":      map[string]any{"total_count": float64(0), "check_runs": []any{}},
		"get_status":          map[string]any{"sha": "v1", "total_count": float64(0), "statuses": []any{}},
	}
	h := TaskHandler{prRead: func(ctx context.Context, route, owner, repo string, n int) (map[string]any, error) {
		if route != "public" || owner != "org" || repo != "Repo" || (n != 12 && n != 13) {
			t.Errorf("unexpected read %s/%s", owner, repo)
		}
		return rows, nil
	}}
	watch := map[string]any{"goal": "https://github.com/org/Repo/pull/12，https://github.com/org/Repo/pull/13"}
	check := func(complete, same bool) {
		t.Helper()
		h.observePRs(t.Context(), "beta", watch, "delivery")
		p := object(watch["pullRequests"])
		if p["complete"] != complete || (p["unchanged"] == true) != same {
			t.Fatalf("unexpected snapshot %v", p)
		}
	}
	check(true, false)
	check(true, true)
	rows["get_comments"] = []any{map[string]any{"id": 1, "body": "fix me"}}
	check(true, false)
	check(true, true)
	object(rows["get"])["mergeable_state"] = "dirty"
	check(true, false)
	object(rows["get_check_runs"])["total_count"] = float64(1)
	check(false, false)
	object(rows["get_check_runs"])["check_runs"] = []any{map[string]any{"conclusion": "failure"}}
	check(true, false)
	object(rows["get_status"])["sha"] = "v0"
	check(false, false)
	object(rows["get_status"])["sha"] = "v1"
	watch["goal"] = "https://github.com/org/private/pull/12"
	check(false, false)
}

func TestLeaderWaitsForReviewedPRSnapshot(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	ctx := t.Context()
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	const key = "teams/alpha/shared/tasks/main/meta.json"
	task, _ := h.coordination.read(ctx, key)
	task["status"] = "in_progress"
	for _, node := range task["tasks"].([]any) {
		object(node)["status"] = "completed"
	}
	putTask(store, key, task)
	t.Setenv("AGENTTEAMS_PR_WATCH_ROUTES", `{"alpha":{"org/repo":"gh"}}`)
	checks := map[string]any{"total_count": float64(0), "check_runs": []any{}}
	h.prRead = func(context.Context, string, string, string, int) (map[string]any, error) {
		return map[string]any{
			"get":          map[string]any{"head": map[string]any{"sha": "a"}, "state": "open"},
			"get_comments": []any{}, "get_reviews": []any{}, "get_review_comments": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "review_threads": []any{}},
			"get_check_runs": checks, "get_status": map[string]any{"sha": "a", "total_count": float64(0), "statuses": []any{}},
		}, nil
	}
	cfg := persistCall(t, h, leader, persistInput{Mode: "follow_up", Goal: "https://github.com/org/repo/pull/1"}, 200)
	obs := persistInput{Mode: "observe", Generation: coordinationString(cfg, "generation"), State: "checking"}
	tick := func(mark string) map[string]any {
		obs.Fingerprint = strings.Repeat(mark, 64)
		persistCall(t, h, leader, obs, 200)
		obs.Previous = obs.Fingerprint
		got, _ := h.coordination.read(ctx, key)
		return got
	}
	delivery := func(m map[string]any) string { return coordinationString(coordinationMap(m, "persist"), "delivery") }
	first := tick("a")
	second := tick("b")
	if _, ok := prWaitNotice(second, delivery(second)); ok {
		t.Fatal("unreviewed snapshot skipped")
	}
	ack := persistInput{Mode: "wait_for_pr_change", Generation: obs.Generation, Delivery: delivery(first), PRReport: "zh"}
	persistCall(t, h, leader, ack, 409)
	ack.Delivery = delivery(second)
	persistCall(t, h, leader, ack, 200)
	third := tick("c")
	if text, ok := prWaitNotice(third, delivery(third)); !ok || text != "PR 状态无更新，下一轮继续。" {
		t.Fatal(text, ok)
	}
	var sends int
	mx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends++
		var content map[string]any
		json.NewDecoder(r.Body).Decode(&content)
		if !strings.Contains(r.URL.Path, "/send/m.room.message/") || content["org.agentteams.coordination"] != nil || content["body"] != "PR 状态无更新，下一轮继续。" || content["org.agentteams.progress_only"] != true {
			t.Errorf("unexpected notice %s %v", r.URL.Path, content)
		}
		w.Write([]byte(`{"event_id":"$status"}`))
	}))
	defer mx.Close()
	h.coordination.deps.MatrixConfig.ServerURL = mx.URL
	e, err := h.coordination.resolve(ctx, coordinationEvent{Kind: "task_persist", MainTaskID: "main", DeliveryID: delivery(third)}, leader)
	if err != nil {
		t.Fatal(err)
	}
	d := coordinationDelivery{Event: e, Transport: "matrix", Status: "queued"}
	h.coordination.advance(ctx, &d, func() error { return nil })
	if sends != 1 || d.Status != "completed" || d.MatrixEventID != "$status" {
		t.Fatalf("sent %d status %s err %s protocol %s", sends, d.Status, d.Error, e.Protocol)
	}
	object(third["tasks"].([]any)[0])["submission_id"] = "new"
	if _, ok := prWaitNotice(third, delivery(third)); ok {
		t.Fatal("plan changed")
	}
	checks["total_count"] = float64(1)
	checks["check_runs"] = []any{map[string]any{"status": "in_progress"}}
	fourth := tick("d")
	if _, ok := prWaitNotice(fourth, delivery(fourth)); ok {
		t.Fatal("CI started")
	}
	ack.Delivery = delivery(fourth)
	ack.PRReport = "quiet"
	persistCall(t, h, leader, ack, 200)
	fifth := tick("e")
	if text, ok := prWaitNotice(fifth, delivery(fifth)); text != "" || !ok {
		t.Fatal("quiet acknowledgement lost")
	}
	checks["check_runs"] = []any{map[string]any{"conclusion": "success"}}
	sixth := tick("f")
	if _, ok := prWaitNotice(sixth, delivery(sixth)); ok {
		t.Fatal("CI finished")
	}
}
