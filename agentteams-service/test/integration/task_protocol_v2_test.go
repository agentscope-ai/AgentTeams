//go:build integration

package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestProtocolV2ReviewAndResultFences(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "pv2", Name: "PV2", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatal(err)
	}
	h := &task.Handler{Store: s, ProtocolEnforce: true}
	mux := http.NewServeMux()
	h.Register(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	hdr := func(actor string) map[string]string {
		return map[string]string{"X-Atf-Actor-Type": "worker", "X-Atf-Actor": actor, "Content-Type": "application/json"}
	}
	critic := map[string]string{"X-Atf-Actor-Type": "human", "X-Atf-Actor": "critic1", "Content-Type": "application/json"}
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks", `{"project_uid":"`+project+`","title":"PV2 task","decision_class":"r1"}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/claim", `{"holder_id":"w1"}`, hdr("w1")); code != http.StatusOK {
		t.Fatalf("claim = %d %v", code, body)
	}
	submit := `{"submission_id":"sub1","result_status":"SUCCESS","result":{"status":"SUCCESS","summary":"done"}}`
	if code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/submit", submit, hdr("w1")); code != http.StatusOK {
		t.Fatalf("submit = %d %v", code, body)
	}
	accept := `{"submission_id":"sub1","result_status":"SUCCESS"}`
	if code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/accept", accept, critic); code != http.StatusConflict {
		t.Fatalf("accept without review = %d %v", code, body)
	}
	if e, _ := body["error"].(map[string]any); e["code"] != "review_missing" {
		t.Fatalf("review gate code = %v", body)
	}
	if code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/reviews", `{"verdict":"pass"}`, hdr("w1")); code != http.StatusForbidden {
		t.Fatalf("self review = %d", code)
	}
	if code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/reviews", `{"verdict":"pass"}`, critic); code != http.StatusOK {
		t.Fatalf("review = %d %v", code, body)
	}
	if code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/accept", accept, critic); code != http.StatusConflict {
		t.Fatalf("r1 approval gate = %d %v", code, body)
	}
	if e, _ := body["error"].(map[string]any); e["code"] != "approval_required" {
		t.Fatalf("approval gate code = %v", body)
	}
	// result status fence
	if code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/accept", `{"submission_id":"sub1","result_status":"BLOCKED"}`, critic); code != http.StatusConflict {
		t.Fatalf("status fence = %d %v", code, body)
	}
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO approvals (approval_id, subject_type, subject_id, action, requested_by_uid, approver_uid, status, resolved_role, version, created_at) VALUES ('appr1', 'task', ?, 'accept', 'leader1', 'h1', 'approved', 'human', 1, NOW(6))", id); err != nil {
		t.Fatal(err)
	}
	if code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/accept", accept, critic); code != http.StatusOK {
		t.Fatalf("accept = %d %v", code, body)
	}
}

func TestProtocolResubmissionReviewFenceAndConflict(t *testing.T) {
	ts, s := newTaskHTTPEnforce(t)
	ctx := context.Background()
	project := task.NewID()
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "resub-" + project, Name: "R", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatal(err)
	}
	mk := func() string {
		code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks", `{"project_uid":"`+project+`","title":"r4","decision_class":"r4"}`, nil)
		if code != http.StatusCreated {
			t.Fatalf("create = %d %v", code, body)
		}
		id, _ := body["id"].(string)
		if id == "" {
			t.Fatalf("create response has no id: %v", body)
		}
		if code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/start", "", nil); code != http.StatusOK {
			t.Fatalf("start = %d %v", code, body)
		}
		return id
	}
	submit := func(id, sub, summary string) (int, map[string]any) {
		return httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/submit", `{"submission_id":"`+sub+`","result_status":"SUCCESS","result":{"status":"SUCCESS","summary":"`+summary+`"}}`, nil)
	}
	id := mk()
	if code, body := submit(id, "subA", "one"); code != http.StatusOK {
		t.Fatalf("submit = %d %v", code, body)
	}
	if code, body := submit(id, "subA", "two"); code != http.StatusConflict {
		t.Fatalf("changed resubmit = %d %v", code, body)
	} else if e, _ := body["error"].(map[string]any); e["code"] != "submission_conflict" {
		t.Fatalf("resubmit code = %v", body)
	}
	if code, body := submit(id, "subA", "one"); code != http.StatusOK {
		t.Fatalf("exact resubmit = %d %v", code, body)
	}
	if code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/reviews", `{"verdict":"pass"}`, map[string]string{"X-Atf-Actor-Type": "human", "X-Atf-Actor": "critic"}); code != http.StatusOK {
		t.Fatalf("review = %d %v", code, body)
	}
	if code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/accept", `{"submission_id":"subA","result_status":"SUCCESS"}`, nil); code != http.StatusOK {
		t.Fatalf("accept = %d %v", code, body)
	}
	// A new submission invalidates the previous review: revision -> submit ->
	// accept must fail review_missing until reviewed again.
	id = mk()
	if code, body := submit(id, "sub1", "first"); code != http.StatusOK {
		t.Fatalf("submit1 = %d %v", code, body)
	}
	if code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/reviews", `{"verdict":"pass"}`, map[string]string{"X-Atf-Actor-Type": "human", "X-Atf-Actor": "critic"}); code != http.StatusOK {
		t.Fatalf("review1 = %d %v", code, body)
	}
	if code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/block", `{"reason":"redo"}`, nil); code != http.StatusOK {
		t.Fatalf("block = %d %v", code, body)
	}
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO approvals (approval_id, subject_type, subject_id, action, requested_by_uid, approver_uid, status, resolved_role, version, created_at) VALUES ('appr-restore', 'task', ?, 'restore', 'leader1', 'h1', 'approved', 'human', 1, NOW(6))", id); err != nil {
		t.Fatal(err)
	}
	if code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/restore", `{"approval_id":"appr-restore"}`, nil); code != http.StatusOK {
		t.Fatalf("restore = %d %v", code, body)
	}
	if code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/start", "", nil); code != http.StatusOK {
		t.Fatalf("start2 = %d %v", code, body)
	}
	if code, body := submit(id, "sub2", "second"); code != http.StatusOK {
		t.Fatalf("submit2 = %d %v", code, body)
	}
	if code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/accept", `{"submission_id":"sub2","result_status":"SUCCESS"}`, nil); code != http.StatusConflict {
		t.Fatalf("stale review accept = %d %v", code, body)
	} else if e, _ := body["error"].(map[string]any); e["code"] != "review_missing" {
		t.Fatalf("stale review code = %v", body)
	}
	if code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/reviews", `{"verdict":"pass"}`, map[string]string{"X-Atf-Actor-Type": "human", "X-Atf-Actor": "critic"}); code != http.StatusOK {
		t.Fatalf("review2 = %d %v", code, body)
	}
	if code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/accept", `{"submission_id":"sub2","result_status":"SUCCESS"}`, nil); code != http.StatusOK {
		t.Fatalf("accept2 = %d %v", code, body)
	}
}
