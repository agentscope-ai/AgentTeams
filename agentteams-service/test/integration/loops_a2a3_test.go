//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// A2/A3 integration gate (13/30 sections 4/5): independent plans without a
// project (owner=principal), team-only plans, the two-segment loop.trigger
// outbox event, and the accepted -> delivered -> answered machine over HTTP.
func TestLoopPlanA2A3(t *testing.T) {
	ctx := context.Background()
	ts, s := newACLTaskHTTP(t)
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }

	jm := func(v map[string]any) string {
		b, _ := json.Marshal(v)
		return string(b)
	}
	do := func(method, path, body string, headers map[string]string) (int, string) {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, ts.URL+path, rd)
		if err != nil {
			t.Fatalf("request %s %s: %v", method, path, err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return res.StatusCode, string(raw)
	}

	h1 := aclHeaders("human", "h1", "")
	h2 := aclHeaders("human", "h2", "")
	h1TeamA := aclHeaders("human", "h1", "teamA")
	h3TeamB := aclHeaders("human", "h3", "teamB")
	admin := map[string]string{"X-Atf-Actor-Type": "system", "X-Atf-Actor": "svc-admin"}

	code, body := do(http.MethodPost, "/api/v1/loops", jm(map[string]any{"name": "plan-h1"}), h1)
	if code != http.StatusCreated {
		t.Fatalf("independent plan create = %d, body=%s", code, body)
	}
	var plan map[string]any
	if err := json.Unmarshal([]byte(body), &plan); err != nil {
		t.Fatalf("plan json: %v", err)
	}
	if plan["owner_type"] != "user" || plan["owner_id"] != "h1" {
		t.Fatalf("independent plan owner = %v/%v, want user/h1", plan["owner_type"], plan["owner_id"])
	}
	if plan["project_uid"] != "" || plan["team_uid"] != "" {
		t.Fatalf("independent plan scope = project %q team %q, want empty", plan["project_uid"], plan["team_uid"])
	}
	planID := fmt.Sprint(plan["id"])

	// 2. GET /loops is A1-scoped: h2 never sees h1's independent plan.
	if code, body := do(http.MethodGet, "/api/v1/loops", "", h2); code != http.StatusOK || strings.Contains(body, planID) {
		t.Fatalf("h2 list = %d body=%s (must not contain h1 plan)", code, body)
	}
	if code, body := do(http.MethodGet, "/api/v1/loops", "", h1); code != http.StatusOK || !strings.Contains(body, planID) {
		t.Fatalf("h1 list = %d body=%s (must contain own plan)", code, body)
	}
	// single read of a foreign independent plan is a 404 (existence hidden).
	if code, _ := do(http.MethodGet, "/api/v1/loops/"+planID, "", h2); code != http.StatusNotFound {
		t.Fatalf("h2 get h1 plan = %d, want 404", code)
	}

	code, body = do(http.MethodPost, "/api/v1/loops", jm(map[string]any{"name": "plan-teamA", "team_uid": "teamA"}), h1TeamA)
	if code != http.StatusCreated {
		t.Fatalf("team-only plan create = %d, body=%s", code, body)
	}
	var teamPlan map[string]any
	if err := json.Unmarshal([]byte(body), &teamPlan); err != nil {
		t.Fatalf("team plan json: %v", err)
	}
	// 13/30 section 4.2: the owner is the creator, not the team.
	if teamPlan["owner_type"] != "user" || teamPlan["owner_id"] != "h1" {
		t.Fatalf("team plan owner = %v/%v, want user/h1", teamPlan["owner_type"], teamPlan["owner_id"])
	}
	teamPlanID := fmt.Sprint(teamPlan["id"])
	if code, _ := do(http.MethodPost, "/api/v1/loops", jm(map[string]any{"name": "plan-foreign", "team_uid": "teamA"}), h3TeamB); code != http.StatusForbidden {
		t.Fatalf("foreign team plan create = %d, want 403", code)
	}
	if code, _ := do(http.MethodGet, "/api/v1/loops/"+teamPlanID, "", h3TeamB); code != http.StatusNotFound {
		t.Fatalf("foreign team plan read = %d, want 404", code)
	}

	// A4 (13/30 section 6): an independent plan (no task_id) creates one
	// execution task per trigger; a task-bound loop would only wake its own
	// task and never create one.
	code, body = do(http.MethodPost, "/api/v1/loops", jm(map[string]any{
		"name": "plan-target", "team_uid": "teamA",
		"target_kind": "worker", "target_id": "worker-9", "target_room_id": "!room:mx",
		"sender_type": "agent", "sender_id": "agent-1", "prompt": "check the board",
	}), admin)
	if code != http.StatusCreated {
		t.Fatalf("target plan create = %d, body=%s", code, body)
	}
	var targetPlan map[string]any
	if err := json.Unmarshal([]byte(body), &targetPlan); err != nil {
		t.Fatalf("target plan json: %v", err)
	}
	targetID := fmt.Sprint(targetPlan["id"])
	if targetPlan["target_kind"] != "worker" || targetPlan["prompt"] != "check the board" {
		t.Fatalf("target plan fields = %v", targetPlan)
	}
	code, body = do(http.MethodPost, "/api/v1/loops/"+targetID+"/trigger", "", admin)
	if code != http.StatusOK {
		t.Fatalf("manual trigger = %d, body=%s", code, body)
	}
	var trig struct {
		Occurrence map[string]any `json:"occurrence"`
	}
	if err := json.Unmarshal([]byte(body), &trig); err != nil {
		t.Fatalf("trigger json: %v", err)
	}
	occID := fmt.Sprint(trig.Occurrence["id"])
	sched := task.NewScheduler(s, nil)
	sched.Clock = func() time.Time { return now }
	if stats, err := sched.Tick(ctx); err != nil || stats.Dispatched != 1 {
		t.Fatalf("tick = %+v %v, want 1 dispatched", stats, err)
	}
	occ, err := s.GetOccurrence(ctx, occID)
	if err != nil {
		t.Fatalf("occurrence read: %v", err)
	}
	if occ.Status != "accepted" {
		t.Fatalf("occurrence status = %q, want accepted", occ.Status)
	}
	if occ.RoomID != "!room:mx" || occ.SenderID != "agent-1" || occ.OwnerType != "system" || occ.OwnerID != "svc-admin" || occ.TaskID == "" {
		t.Fatalf("occurrence identity = room %q sender %q owner %q/%q task %q", occ.RoomID, occ.SenderID, occ.OwnerType, occ.OwnerID, occ.TaskID)
	}
	execTaskID := occ.TaskID
	var payload string
	if err := s.DB.QueryRowContext(ctx, "SELECT payload_json FROM task_outbox WHERE event_kind = 'loop.trigger' AND payload_json LIKE ?", "%"+occID+"%").Scan(&payload); err != nil {
		t.Fatalf("loop.trigger row: %v", err)
	}
	var trigEvent struct {
		Message  map[string]any `json:"message"`
		Dispatch map[string]any `json:"dispatch"`
	}
	if err := json.Unmarshal([]byte(payload), &trigEvent); err != nil {
		t.Fatalf("loop.trigger payload: %v", err)
	}
	if trigEvent.Message["room_id"] != "!room:mx" || trigEvent.Message["sender_id"] != "agent-1" || trigEvent.Message["prompt"] != "check the board" {
		t.Fatalf("message segment = %v", trigEvent.Message)
	}
	if trigEvent.Dispatch["target_kind"] != "worker" || trigEvent.Dispatch["target_id"] != "worker-9" || trigEvent.Dispatch["task_id"] != execTaskID {
		t.Fatalf("dispatch segment = %v", trigEvent.Dispatch)
	}

	statusPath := "/api/v1/loops/" + targetID + "/occurrences/" + occID + "/status"
	if code, _ := do(http.MethodPost, statusPath, jm(map[string]any{"status": "delivered"}), h1TeamA); code != http.StatusForbidden {
		t.Fatalf("non-admin delivered = %d, want 403", code)
	}
	if code, body := do(http.MethodPost, statusPath, jm(map[string]any{"status": "bogus"}), admin); code != http.StatusBadRequest {
		t.Fatalf("bogus status = %d body=%s, want 400", code, body)
	}
	code, body = do(http.MethodPost, statusPath, jm(map[string]any{"status": "delivered"}), admin)
	if code != http.StatusOK {
		t.Fatalf("delivered = %d body=%s", code, body)
	}
	var delivered map[string]any
	if err := json.Unmarshal([]byte(body), &delivered); err != nil {
		t.Fatalf("delivered json: %v", err)
	}
	if delivered["status"] != "delivered" || delivered["delivered_at"] == nil {
		t.Fatalf("delivered view = %v", delivered)
	}
	code, body = do(http.MethodPost, statusPath, jm(map[string]any{"status": "answered", "task_id": "exec-task-7"}), admin)
	if code != http.StatusOK {
		t.Fatalf("answered = %d body=%s", code, body)
	}
	var answered map[string]any
	if err := json.Unmarshal([]byte(body), &answered); err != nil {
		t.Fatalf("answered json: %v", err)
	}
	if answered["status"] != "answered" || answered["task_id"] != "exec-task-7" {
		t.Fatalf("answered view = %v", answered)
	}
	// answered is terminal: no further transitions (409).
	code, body = do(http.MethodPost, statusPath, jm(map[string]any{"status": "delivered"}), admin)
	if code != http.StatusConflict {
		t.Fatalf("delivered after answered = %d body=%s, want 409", code, body)
	}
	if !strings.Contains(body, "occurrence_transition") {
		t.Fatalf("want occurrence_transition code, body=%s", body)
	}
	code, body = do(http.MethodGet, "/api/v1/loops/"+targetID+"/occurrences", "", admin)
	if code != http.StatusOK || !strings.Contains(body, occID) {
		t.Fatalf("occurrence list = %d body=%s", code, body)
	}
}
