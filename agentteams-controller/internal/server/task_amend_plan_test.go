package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func TestLeaderAmendsRunningNodeAssignmentAndDependenciesWithoutSubmission(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if response := callPlan(h, leader, planRequest()); response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	mainKey := "teams/alpha/shared/tasks/main/meta.json"
	mainBytes, _ := store.GetObject(t.Context(), mainKey)
	var main map[string]any
	_ = json.Unmarshal(mainBytes, &main)
	nodes := main["tasks"].([]any)
	oldID := coordinationString(nodes[0].(map[string]any), "task_id")
	childKey := path.Join(path.Dir(path.Dir(mainKey)), oldID, "meta.json")
	body, _ := store.GetObject(t.Context(), childKey)
	var child map[string]any
	_ = json.Unmarshal(body, &child)
	child["status"] = "in_progress"
	putTask(store, childKey, child)
	request := `{"spec":"Reassign implementation and validate it independently","note":"user changed responsibilities","replacementNodes":[{"id":"fix","assignedTo":"second-cr","spec":"Implement updated requirements","dependsOn":[]},{"id":"check","assignedTo":"worker-cr","spec":"Validate the same result","dependsOn":["fix"]}]}`
	for attempt := 0; attempt < 2; attempt++ {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+oldID+"/amend?team=alpha", strings.NewReader(request))
		r.SetPathValue("id", oldID)
		w := httptest.NewRecorder()
		h.AmendTask(w, withCaller(r, leader))
		if w.Code != 200 {
			t.Fatalf("amend attempt %d: %d %s", attempt, w.Code, w.Body.String())
		}
	}
	body, _ = store.GetObject(t.Context(), childKey)
	_ = json.Unmarshal(body, &child)
	if child["status"] != "revision" || child["task_revision"] == nil || child["task_submission"] != nil || child["task_review"] != nil {
		t.Fatalf("invented submission or missing administrative revision: %s", body)
	}
	mainBytes, _ = store.GetObject(t.Context(), mainKey)
	_ = json.Unmarshal(mainBytes, &main)
	if len(main["tasks"].([]any)) != 4 || coordinationMap(main, "task_attempts")[oldID] == nil {
		t.Fatalf("replacement/history not retained: %s", mainBytes)
	}
	for _, item := range main["tasks"].([]any) {
		node := item.(map[string]any)
		if node["task_id"] == oldID {
			t.Fatal("retired node remains active")
		}
		for _, dependency := range node["depends_on"].([]any) {
			if dependency == oldID {
				t.Fatal("consumer still depends on retired node")
			}
		}
	}
}

func TestAmendedNodeRevisionCannotBeForgedThroughMetadata(t *testing.T) {
	w := httptest.NewRecorder()
	if validateTaskReviewCommit(w, []byte(`{"status":"in_progress"}`), []byte(`{"status":"revision","task_revision":{"id":"fake"}}`)) || w.Code != 403 {
		t.Fatal("forged administrative revision accepted")
	}
}

func TestLeaderStructuralAmendPreservesUnverifiedOperation(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	if response := callPlan(h, leader, planRequest()); response.Code != 200 {
		t.Fatal(response.Body.String())
	}
	mainKey := "teams/alpha/shared/tasks/main/meta.json"
	mainBody, _ := store.GetObject(t.Context(), mainKey)
	var main map[string]any
	_ = json.Unmarshal(mainBody, &main)
	id := coordinationString(main["tasks"].([]any)[0].(map[string]any), "task_id")
	childKey := path.Join(path.Dir(path.Dir(mainKey)), id, "meta.json")
	childBody, _ := store.GetObject(t.Context(), childKey)
	var child map[string]any
	_ = json.Unmarshal(childBody, &child)
	child["execution"] = map[string]any{"state": "needs_verification", "checkpoint": map[string]any{"operation": map[string]any{"state": "started", "id": "unconfirmed-write"}}}
	putTask(store, childKey, child)
	before, _ := store.GetObject(t.Context(), childKey)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+id+"/amend?team=alpha", strings.NewReader(`{"spec":"updated","note":"reassign","replacementNodes":[{"id":"fix","assignedTo":"second-cr","spec":"new","dependsOn":[]}]}`))
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	h.AmendTask(w, withCaller(r, leader))
	after, _ := store.GetObject(t.Context(), childKey)
	if w.Code != 409 || string(before) != string(after) {
		t.Fatalf("unconfirmed write changed: %d %s", w.Code, w.Body.String())
	}
}

func TestAmendmentBeginPreservesApprovedInputAndApprovalGate(t *testing.T) {
	h, store, leader, _ := taskPlanFixture(t)
	plan := planRequest()
	plan.Nodes = plan.Nodes[:2]
	plan.Nodes[1].DependsOn = []string{"A"}
	if w := callPlan(h, leader, plan); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	a := taskPlanExecutionID("alpha", "main", "A")
	b := taskPlanExecutionID("alpha", "main", "B")
	sub := submitPlannedCandidate(t, h, store, a, "worker-cr", "approved source")
	key := func(id string) string { return "teams/alpha/shared/tasks/" + id + "/meta.json" }
	load := func(id string) map[string]any {
		result, err := h.coordination.read(t.Context(), key(id))
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	amend := func(id string, split bool) {
		body := map[string]any{"spec": "Preview first", "note": "Wait for confirmation"}
		if split {
			body["replacementNodes"] = []taskPlanNode{
				{ID: "preview", AssignedTo: "second-cr", RequireHumanApproval: true, Spec: "Prepare preview", DependsOn: []string{}},
				{ID: "video", AssignedTo: "second-cr", RequireHumanApproval: true, Spec: "Await approval", DependsOn: []string{"preview"}},
			}
		}
		data, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", "/amend?team=alpha", strings.NewReader(string(data)))
		req.SetPathValue("id", id)
		w := httptest.NewRecorder()
		h.AmendTask(w, withCaller(req, leader))
		if w.Code != 200 {
			t.Fatalf("amend: %d %.150s", w.Code, w.Body.String())
		}
	}
	claim := func(id string) {
		item := load(id)
		if item["status"] != "assigned" {
			t.Fatal("not assigned", item["status"])
		}
		item["execution"] = map[string]any{"generation": 1, "instance_id": "instance-1", "process_id": "process-1", "state": "active"}
		putTask(store, key(id), item)
	}
	amend(b, true)
	roots := load("main")["tasks"].([]any)
	if len(roots) != 3 {
		t.Fatal(len(roots))
	}
	idx := -1
	for i, entry := range roots {
		n := entry.(map[string]any)
		if strings.HasSuffix(n["step_id"].(string), "-preview") {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("missing preview step")
	}
	preview := roots[idx].(map[string]any)["task_id"].(string)
	claim(preview)

	amend(preview, false)
	before := load(a)
	saved := load(b)
	base := load(b)
	delete(base, "task_revision")
	putTask(store, key(b), base)
	req := httptest.NewRequest("POST", "/begin?team=alpha", nil)
	req.SetPathValue("id", preview)
	req.Header.Set("X-AgentTeams-Process-ID", "process-1")
	actor := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "second-cr", Team: "alpha"}
	w := httptest.NewRecorder()
	h.BeginTask(w, withCaller(req, actor))
	if w.Code != 409 {
		t.Fatalf("missing amendment unexpectedly accepted: %d", w.Code)
	}
	putTask(store, key(b), saved)
	for round := 1; round <= 2; round++ {
		w = httptest.NewRecorder()
		h.BeginTask(w, withCaller(req, actor))
		if w.Code != 200 {
			t.Fatalf("got %d %.160s", w.Code, w.Body.String())
		}
		var resp struct {
			Inputs []taskInputContext `json:"inputs"`
		}
		if json.Unmarshal(w.Body.Bytes(), &resp) != nil || len(resp.Inputs) != 1 || resp.Inputs[0].SubmissionID != sub || resp.Inputs[0].TaskID != a || !resp.Inputs[0].ReadOnly {
			t.Fatal("wrong dependency")
		}
	}
	if load(a)["submission_id"] != before["submission_id"] || load(preview)["status"] != "in_progress" {
		t.Fatal("unexpected advance")
	}
	id := submitPlannedCandidate(t, h, store, preview, "second-cr", "static-only")
	if id == "" || load(preview)["status"] != "submitted" {
		t.Fatal("expected pending approval")
	}
	data, _ := json.Marshal(taskReviewRequest{SubmissionID: id, Note: "Check approval gate"})
	check := httptest.NewRequest("POST", "/accept", strings.NewReader(string(data)))
	check.SetPathValue("id", preview)
	res := httptest.NewRecorder()
	h.ReviewTask(true)(res, withCaller(check, leader))
	if res.Code != 409 || !strings.Contains(res.Body.String(), "independently resolved human approval") || load(preview)["status"] != "submitted" {
		t.Fatal("approved without human")
	}
	for _, it := range load("main")["tasks"].([]any) {
		node := it.(map[string]any)
		if strings.HasSuffix(node["step_id"].(string), "-video") && node["status"] != "planned" {
			t.Fatal("downstream activated too soon")
		}
	}
}

func TestLeaderRemovePlannedNode(t *testing.T) {
	for _, approval := range []bool{false, true} {
		h, store, leader, _ := taskPlanFixture(t)
		p := planRequest()
		p.Nodes[1].DependsOn = []string{"A"}
		p.Nodes[1].RequireHumanApproval = approval
		if w := callPlan(h, leader, p); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		read := func(id string) map[string]any {
			b, err := store.GetObject(t.Context(), "teams/alpha/shared/tasks/"+id+"/meta.json")
			var v map[string]any
			if err != nil || json.Unmarshal(b, &v) != nil {
				t.Fatal(id, err)
			}
			return v
		}
		id := func(step string) string { return taskPlanExecutionID("alpha", "main", step) }
		remove := func(step string, c *authpkg.CallerIdentity, code int) {
			r := httptest.NewRequest("POST", "/api/v1/tasks/"+id(step)+"/amend?team=alpha", strings.NewReader(`{"remove":true,"note":"duplicate step"}`))
			r.SetPathValue("id", id(step))
			w := httptest.NewRecorder()
			h.AmendTask(w, withCaller(r, c))
			if w.Code != code {
				t.Fatalf("%s: %d %s", step, w.Code, w.Body.String())
			}
		}
		remove("A", leader, 409)
		remove("B", &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "worker-cr"}, 403)
		if approval {
			remove("B", leader, 409)
			continue
		}
		remove("B", leader, 200)
		remove("B", leader, 200)
		m := read("main")
		nodes := m["tasks"].([]any)
		if len(nodes) != 2 || !taskReviewArchived(m, read(id("B"))) {
			t.Fatalf("bad removal %v", nodes)
		}
		for _, n := range nodes {
			node := n.(map[string]any)
			if node["task_id"] == id("B") {
				t.Fatal("removed node remains")
			}
			if node["task_id"] == id("C") {
				deps := node["depends_on"].([]any)
				if len(deps) != 1 || deps[0] != id("A") || node["status"] != "planned" {
					t.Fatal(node)
				}
			}
		}
	}
}

func TestRetireObsoleteSubmission(t *testing.T) {
	for _, decision := range []string{"pending", "rejected"} {
		t.Run(decision, func(t *testing.T) {
			h, store, leader, _ := taskPlanFixtureWithStatus(t, true)
			if w := callPlan(h, leader, planRequest()); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			const key = "teams/alpha/shared/tasks/main/meta.json"
			main, _ := h.coordination.read(t.Context(), key)
			nodes := main["tasks"].([]any)
			n, b := nodes[0].(map[string]any), nodes[1].(map[string]any)
			id := n["task_id"].(string)
			ck := "teams/alpha/shared/tasks/" + id + "/meta.json"
			child, _ := h.coordination.read(t.Context(), ck)
			n["status"], n["decision_class"] = "in_progress", "r1"
			main["status"] = "in_progress"
			child["status"], child["decision_class"], child["result_status"], child["submission_id"] = "submitted", "r1", "SUCCESS", "candidate"
			record := map[string]any{"kind": "approval", "submissionId": "candidate", "resolved": decision == "rejected"}
			if decision == "rejected" {
				record["decision"] = decision
			}
			child["attention"] = []any{record}
			putTask(store, ck, child)
			remove := func(code int) {
				r := httptest.NewRequest("POST", "/api/v1/tasks/"+id+"/amend?team=alpha", strings.NewReader(`{"remove":true,"note":"Changed goal covered by accepted sibling"}`))
				r.SetPathValue("id", id)
				w := httptest.NewRecorder()
				h.AmendTask(w, withCaller(r, leader))
				if w.Code != code {
					t.Fatalf("%d %s", w.Code, w.Body.String())
				}
			}
			b["depends_on"] = []string{id}
			putTask(store, key, main)
			remove(409)
			main["tasks"] = nodes[:2]
			b["depends_on"], b["status"], b["submission_id"] = []string{}, "completed", "proof"
			putTask(store, key, main)
			remove(200)
			remove(200)
			got, _ := h.coordination.read(t.Context(), key)
			saved, _ := h.coordination.read(t.Context(), ck)
			if !taskReviewArchived(got, saved) || !coordinationReady(got) || len(got["tasks"].([]any)) != 1 || saved["status"] != "revision" || saved["task_review"] != nil {
				t.Fatalf("not retired %v %v", got["tasks"], saved["status"])
			}
			rec := saved["attention"].([]any)[0].(map[string]any)
			if rec["resolved"] != true || decision == "rejected" && rec["decision"] != "rejected" || decision == "pending" && rec["resolvedVia"] != "superseded" {
				t.Fatal(rec)
			}
		})
	}
}
