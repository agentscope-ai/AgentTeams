package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func adjustStep(h *ProjectHandler, leader *authpkg.CallerIdentity, id string, input taskAmendRequest) *httptest.ResponseRecorder {
	b, _ := json.Marshal(input)
	r := httptest.NewRequest("POST", "/amend?team=alpha", strings.NewReader(string(b)))
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	h.AmendTask(w, withCaller(r, leader))
	return w
}

func TestAdjustmentReworkThroughCompletion(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	p := planRequest()
	p.Nodes[1].DependsOn = []string{"A"}
	if w := callPlan(h, leader, p); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	root := "teams/alpha/shared/tasks/"
	id := func(step string) string { return taskPlanExecutionID("alpha", "main", step) }
	updated := taskAmendRequest{Spec: "latest approved requirement", Note: "change"}
	for _, step := range []string{"A", "B"} {
		if w := adjustStep(h, leader, id(step), updated); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	sub := submitPlannedCandidate(t, h, store, id("A"), "worker-cr", "v1")
	w := callTaskRework(h, leader, id("A"), sub)
	var out struct{ Task taskResource }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatal(w.Body.String())
	}
	if w := adjustStep(h, leader, id("B"), taskAmendRequest{Spec: "stale", Note: "late"}); w.Code != 409 {
		t.Errorf("retired execution accepted amendment: %d", w.Code)
	}
	// A retired execution in the same room must not shadow the active one.
	current := out.Task.Nodes[0]
	ctx := withCaller(httptest.NewRequest("GET", "/", nil), &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: current.AssignedTo, Team: "alpha"}).Context()
	live, _ := h.coordination.read(t.Context(), root+current.TaskID+"/meta.json")
	retiredA, _ := h.coordination.read(t.Context(), root+id("A")+"/meta.json")
	retiredA["status"] = "in_progress"
	putTask(store, root+id("A")+"/meta.json", retiredA)
	// The in-memory store lists objects recursively. Model mc's directory entries.
	for _, name := range []string{"main", id("A"), current.TaskID} {
		if err := store.PutObject(t.Context(), root+name+"/", nil); err != nil {
			t.Fatal(err)
		}
	}
	binding, err := NewTaskRecoveryHandler(h, ServerDeps{}).roomTaskBinding(ctx, coordinationString(live, "room_id"))
	if err != nil || binding == nil || binding.ExecutionTaskID != current.TaskID {
		t.Fatalf("retired execution shadowed current assignment: %+v %v", binding, err)
	}
	key := root + id("B") + "/meta.json"
	retired, _ := h.coordination.read(t.Context(), key)
	retired["task_notifications"] = map[string]any{"assigned": taskNotificationIntent{Status: "pending"}}
	putTask(store, key, retired)
	if result := h.flushTaskNotification(t.Context(), key, "assigned"); result.Status != "superseded" {
		t.Fatalf("stale wake: %+v", result)
	}
	for i, n := range out.Task.Nodes {
		child, err := h.coordination.read(t.Context(), root+n.TaskID+"/meta.json")
		if err != nil {
			t.Fatal(err)
		}
		if i < 2 && !strings.Contains(coordinationString(child, "spec"), updated.Spec) {
			t.Errorf("step %s lost amendment", n.ID)
		}
		submitPlannedCandidate(t, h, store, n.TaskID, n.AssignedTo, "updated "+n.ID)
	}
	if w := callTaskComplete(h, leader, "Fully corrected"); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	main, _ := h.coordination.read(t.Context(), root+"main/meta.json")
	activeRow := main["tasks"].([]any)[0].(map[string]any)
	oldID := activeRow["task_id"]
	activeRow["task_id"] = id("B")
	putTask(store, root+"main/meta.json", main)
	if _, err := taskRoomDirectories(t.Context(), store, coordinationString(main, "room_id"), "alpha"); err != errActiveTaskRoom {
		t.Fatal("historical marker overrode active membership")
	}
	activeRow["task_id"] = oldID
	putTask(store, root+"main/meta.json", main)
	if dirs, err := taskRoomDirectories(t.Context(), store, coordinationString(main, "room_id"), "alpha"); err != nil || len(dirs) == 0 {
		t.Errorf("retired step prevents room cleanup: %v", err)
	}
}

func TestAdjustmentLostReceiptAndFlow(t *testing.T) {
	for _, remove := range []bool{false, true} {
		h, store, leader := nativeOperationFixture(t)
		p := planRequest()
		p.Nodes[1].DependsOn = []string{"A"}
		if w := callPlan(h, leader, p); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		id := func(step string) string { return taskPlanExecutionID("alpha", "main", step) }
		in := taskAmendRequest{Remove: remove, Note: "simplify"}
		if !remove {
			in.Spec = "new"
			in.ReplacementNodes = []taskPlanNode{{ID: "fix", AssignedTo: "worker-cr", Spec: "changed", DependsOn: []string{}}}
		}
		data, _ := json.Marshal(in)
		var args map[string]any
		json.Unmarshal(data, &args)
		args["action"], args["taskId"] = "amend", id("B")
		begin := map[string]any{"mode": "begin", "arguments": args}
		if remove {
			args["taskId"] = id("A")
			if w, _ := callNativeOperation(h, leader, begin); w.Code != 409 {
				t.Fatal("admitted removal of active step")
			}
			args["taskId"] = id("B")
		}
		if w, res := callNativeOperation(h, leader, begin); w.Code != 200 || res["mode"] != "execute" {
			t.Fatal(w.Body.String())
		}
		if w := adjustStep(h, leader, id("B"), in); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		args["note"] = "different intent"
		if w, _ := callNativeOperation(h, leader, begin); w.Code != 409 {
			t.Fatal("recovered unrelated operation")
		}
		args["note"] = in.Note
		if w, res := callNativeOperation(h, leader, begin); w.Code != 200 || res["mode"] != "recovered" {
			t.Errorf("lost amendment remove=%v: %d %s", remove, w.Code, w.Body.String())
		}
		main, _ := h.coordination.read(t.Context(), "teams/alpha/shared/tasks/main/meta.json")
		for _, item := range main["tasks"].([]any) {
			n := item.(map[string]any)
			submitPlannedCandidate(t, h, store, n["task_id"].(string), n["assigned_to"].(string), "new")
		}
		if w := callTaskComplete(h, leader, "accepted"); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
}
