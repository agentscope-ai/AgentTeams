//go:build integration

package integration

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestApprovalPolicySemantics(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	mustTask(t, s, "ap1")
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/ap1/approvals", `{"reason":"rollback"}`, map[string]string{"X-Atf-Actor-Type": "human", "X-Atf-Actor": "h-requester"})
	if code != http.StatusOK || body["status"] != "pending" {
		t.Fatalf("request = %d %v", code, body)
	}
	if body["required_role"] != "" || body["quorum"] != float64(1) {
		t.Fatalf("policy fields = %v", body)
	}
	id := body["approval_id"].(string)
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/approvals/"+id+"/decide", `{"decision":"approve"}`, map[string]string{"X-Atf-Actor-Type": "human", "X-Atf-Actor": "h-requester"})
	if code != http.StatusForbidden {
		t.Fatalf("self approve = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/approvals/"+id+"/decide", `{"decision":"approve"}`, map[string]string{"X-Atf-Actor-Type": "worker", "X-Atf-Actor": "w1"})
	if code != http.StatusForbidden {
		t.Fatalf("worker approve = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/approvals/"+id+"/decide", `{"decision":"approve"}`, map[string]string{"X-Atf-Actor-Type": "human", "X-Atf-Actor": "h-approver", "If-Match": "99"})
	if code != http.StatusConflict {
		t.Fatalf("stale if-match = %d", code)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/approvals/"+id+"/decide", `{"decision":"approve","comment":"ok"}`, map[string]string{"X-Atf-Actor-Type": "human", "X-Atf-Actor": "h-approver"})
	if code != http.StatusOK || body["status"] != "approved" {
		t.Fatalf("approve = %d %v", code, body)
	}
	if body["resolved_actor"] != "h-approver" || body["resolved_via"] != "approval_api" || body["resolved_role"] != "human" {
		t.Fatalf("resolved = %v", body)
	}
	// pending approvals expire to rejected and cannot be used
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/ap1/approvals", `{"reason":"expire"}`, map[string]string{"X-Atf-Actor-Type": "human", "X-Atf-Actor": "h-req2"})
	if code != http.StatusOK {
		t.Fatalf("request2 = %d %v", code, body)
	}
	id2 := body["approval_id"].(string)
	if _, err := s.DB.ExecContext(ctx, "UPDATE approvals SET expires_at = ? WHERE approval_id = ?", time.Now().Add(-time.Hour), id2); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ExpireApprovals(ctx, time.Now()); err != nil || n != 1 {
		t.Fatalf("expire = %d, %v", n, err)
	}
	if a, _ := s.GetApproval(ctx, id2); a.Status != "rejected" || a.Decision != "expired" || a.ResolvedVia != "timeout" {
		t.Fatalf("expired approval = %+v", a)
	}
}

func TestApprovalTimeoutScanner(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	base := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return base }
	mustTask(t, s, "ap2")
	a, err := s.RequestApproval(ctx, "task", "ap2", "restore", task.Actor{Type: "human", ID: "h1"}, "x")
	if err != nil {
		t.Fatal(err)
	}
	if a.ExpiresAt.IsZero() {
		t.Fatal("approval has no expiry")
	}
	n, err := s.ExpireApprovals(ctx, base)
	if err != nil || n != 0 {
		t.Fatalf("premature expiry = %d, %v", n, err)
	}
	if n, err = s.ExpireApprovals(ctx, base.Add(25*time.Hour)); err != nil || n != 1 {
		t.Fatalf("expiry = %d, %v", n, err)
	}
}

func TestArtifactRegisterAndDependencyGate(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	mustTask(t, s, "dep1")
	mustTask(t, s, "dep2")
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO task_dependencies (task_id, depends_on_task_id, state, updated_at) VALUES ('dep2', 'dep1', 'pending', NOW(6))"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Transition(ctx, "dep2", task.ActionStart, task.Actor{Type: "system", ID: "admin"}, task.TransitionOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Transition(ctx, "dep2", task.ActionSubmit, task.Actor{Type: "system", ID: "admin"}, task.TransitionOpts{SubmissionID: "s-dep2"}); err != nil {
		t.Fatal(err)
	}
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/dep2/accept", "", nil)
	if code != http.StatusConflict {
		t.Fatalf("dependency gate = %d %v", code, body)
	}
	if e, _ := body["error"].(map[string]any); e["code"] != "dependency_not_satisfied" {
		t.Fatalf("dependency code = %v", body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/dep1/artifacts", `{"name":"r.md","object_key":"../escape","sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`, nil)
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("unsafe artifact = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/dep1/artifacts", `{"name":"r.md","object_key":"artifacts/r.md","sha256":"deadbeef"}`, nil)
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("bad sha = %d %v", code, body)
	}
	sha := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/dep1/artifacts", `{"name":"r.md","object_key":"artifacts/r.md","sha256":"`+sha+`","size":12}`, nil)
	if code != http.StatusCreated {
		t.Fatalf("artifact = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/dep1/artifacts", "", nil)
	if code != http.StatusOK {
		t.Fatalf("list artifacts = %d %v", code, body)
	}
}
