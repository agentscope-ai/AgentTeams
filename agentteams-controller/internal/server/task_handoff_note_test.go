package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func TestHandoffNotificationCarriesTaskIdentity(t *testing.T) {
	event := coordinationEvent{Kind: "handoff", Recipient: "@lead:test", Actor: "@manager:test", Protocol: "task/v1", Tasks: []mainTaskRequest{{TaskID: "task-sw01", Title: "SW-01 smoke"}}}
	body, _ := coordinationMatrixNotification(event, nil)["body"].(string)
	if !strings.Contains(body, "task-sw01") || !strings.Contains(body, "SW-01 smoke") {
		t.Fatalf("handoff body lacks task identity: %q", body)
	}
}

func TestTaskHandoffNoteIsOptionalAndUsesTheCanonicalRecipient(t *testing.T) {
	for _, kind := range []string{"task_assigned", "main_task_ready"} {
		e := coordinationEvent{Protocol: "task/v1", Kind: kind, TaskID: "test", Recipient: "@tester:local", Handoff: "请独立验证 <button> 交互。"}
		content := coordinationMatrixNotification(e, nil)
		if content["body"] != "@tester:local 请独立验证 <button> 交互。" || !strings.Contains(content["formatted_body"].(string), "&lt;button&gt;") {
			t.Fatalf("model handoff was lost or not escaped: %v", content)
		}
		if ids := content["m.mentions"].(map[string]any)["user_ids"].([]string); len(ids) != 1 || ids[0] != e.Recipient {
			t.Fatalf("recipient changed: %v", ids)
		}
		e.Handoff = ""
		if body := coordinationMatrixNotification(e, nil)["body"].(string); body == "@tester:local " || strings.Contains(body, "请继续开始") {
			t.Fatalf("missing natural default notification: %s", body)
		}
	}
}

func TestOmittedHandoffPreservesLegacySubmissionDigestInput(t *testing.T) {
	input := taskSubmitRequest{Summary: "Done", Artifacts: []string{}, Report: "Evidence", Status: "SUCCESS"}
	body, _ := json.Marshal(input)
	if string(body) != `{"summary":"Done","artifacts":[],"report":"Evidence","status":"SUCCESS"}` {
		t.Fatalf("old submission bytes changed: %s", body)
	}
}

func TestSubmittedHandoffFlowsToDependenciesAndLeader(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatalf("plan: %d %s", w.Code, w.Body.String())
	}
	submit := func(node, worker, note string) {
		t.Helper()
		id := taskPlanExecutionID("alpha", "main", node)
		key := "teams/alpha/shared/tasks/" + id + "/meta.json"
		child, err := h.coordination.read(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		child["execution"] = map[string]any{"generation": 1, "instance_id": "instance-1", "process_id": "process-1", "state": "active"}
		putTask(store, key, child)
		caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: worker, Team: "alpha"}
		call := func(action, body string) {
			r := httptest.NewRequest("POST", "/"+action, strings.NewReader(body))
			r.SetPathValue("id", id)
			r.Header.Set("X-AgentTeams-Process-ID", "process-1")
			w := httptest.NewRecorder()
			if action == "begin" {
				h.BeginTask(w, withCaller(r, caller))
				var result struct {
					Next []string `json:"nextTaskTitles"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
					t.Fatal(err)
				}
				if (node == "B" && strings.Join(result.Next, ",") != "Integrate") || (node != "B" && len(result.Next) != 0) {
					t.Fatalf("%s: unexpected handoff context %v", node, result.Next)
				}
			} else {
				h.SubmitTask(w, withCaller(r, caller))
			}
			if w.Code != 200 {
				t.Fatalf("%s %s: %d %s", action, node, w.Code, w.Body.String())
			}
		}
		call("begin", "")
		body, _ := json.Marshal(taskSubmitRequest{Summary: "Actual result " + node, Handoff: note, Status: "SUCCESS"})
		call("submit", string(body))
		call("submit", string(body)) // Retries reuse the same frozen note and notification.
		child, _ = h.coordination.read(t.Context(), key)
		if taskHandoffOf(child).Note != note {
			t.Fatalf("note not frozen with submission: %v", child["task_handoff"])
		}
	}
	submit("A", "worker-cr", "A inputs are ready.")
	submit("B", "second-cr", "Both inputs are ready; integrate and verify them.")
	c := taskPlanExecutionID("alpha", "main", "C")
	child, _ := h.coordination.read(t.Context(), "teams/alpha/shared/tasks/"+c+"/meta.json")
	var notices map[string]taskNotificationIntent
	body, _ := json.Marshal(child["task_notifications"])
	_ = json.Unmarshal(body, &notices)
	e := notices["assigned"].Event
	e.Handoff = "forged transport text"
	resolved, err := h.coordination.resolve(t.Context(), e, &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "second-cr", Team: "alpha"})
	if err != nil || resolved.Handoff != "Both inputs are ready; integrate and verify them." {
		t.Fatalf("downstream note not resolved from saved submission: %v %v", resolved, err)
	}
	submit("C", "worker-cr", "Integration passed; please review the final delivery.")
	main, _ := h.coordination.read(t.Context(), "teams/alpha/shared/tasks/main/meta.json")
	body, _ = json.Marshal(main["task_notifications"])
	_ = json.Unmarshal(body, &notices)
	resolved, err = h.coordination.resolve(t.Context(), notices["ready"].Event, &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "worker-cr", Team: "alpha"})
	if err != nil || resolved.Handoff != "Integration passed; please review the final delivery." || resolved.Text == resolved.Handoff {
		t.Fatalf("Leader note lost or mixed with internal context: %v %v", resolved, err)
	}

	matrix := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"event_id":"$leader-handoff"}`))
	}))
	defer matrix.Close()
	h.coordination.deps.MatrixConfig.ServerURL = matrix.URL
	publish := func(node string) {
		key := "teams/alpha/shared/tasks/" + taskPlanExecutionID("alpha", "main", node) + "/meta.json"
		stage, err := h.coordination.read(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		coordinationMap(stage, "execution")["checkpoint"] = map[string]any{"delivery": "delivered", "reply_event": "$result-" + node}
		putTask(store, key, stage)
	}
	publish("A")
	publish("B")
	d := coordinationDelivery{Event: resolved, Transport: "matrix", Status: "queued", Created: time.Now()}
	advance := func(d *coordinationDelivery) {
		h.coordination.advance(t.Context(), d, func() error { return nil })
	}
	advance(&d)
	if d.Status != "queued" || d.Error != "" || d.MatrixEventID != "" {
		t.Fatalf("Leader notified before C published its result: %+v", d)
	}
	expired := d
	expired.Created = time.Now().Add(-31 * time.Second)
	advance(&expired)
	if expired.MatrixEventID != "$leader-handoff" {
		t.Fatalf("missing chat receipt stalled acceptance: %+v", expired)
	}
	publish("C")
	advance(&d)
	if d.MatrixEventID != "$leader-handoff" {
		t.Fatalf("published result did not release Leader handoff: %+v", d)
	}
}

func TestHandoffOnlyNamesNextWork(t *testing.T) {
	nodes := []projectTaskMeta{
		{TaskID: "a", Title: "立论", Status: "completed"},
		{TaskID: "b", Title: "反驳", Status: "in_progress"},
		{TaskID: "c", Title: "结辩", Status: "planned", DependsOn: []string{"a", "b"}},
		{TaskID: "d", Title: "评分", Status: "planned", DependsOn: []string{"a", "b", "c"}},
		{TaskID: "e", Title: "其他", Status: "planned", DependsOn: []string{"a"}},
	}
	if titles := nextTaskTitles(nodes, "b"); len(titles) != 1 || titles[0] != "结辩" {
		t.Fatalf("expected only the next unlocked step, got %v", titles)
	}
	nodes[3].DependsOn = []string{"b"}
	if titles := nextTaskTitles(nodes, "b"); len(titles) != 2 {
		t.Fatalf("lost a parallel branch: %v", titles)
	}
	p := map[string]any{"tasks": []any{
		map[string]any{"task_id": "a", "title": "立论"},
		map[string]any{"task_id": "b", "title": "反驳"},
		map[string]any{"task_id": "c", "title": "结辩", "depends_on": []any{"a", "b"}},
	}}
	e := coordinationEvent{Protocol: "task/v1", Kind: "task_assigned", TaskID: "c", Recipient: "@pro:test", ActorRole: authpkg.RoleWorker}
	body := coordinationMatrixNotification(e, p)["body"].(string)
	if strings.Contains(body, "立论") || strings.Contains(body, "反驳") || !strings.Contains(body, "结辩") {
		t.Fatalf("unexpected fallback: %s", body)
	}
}
