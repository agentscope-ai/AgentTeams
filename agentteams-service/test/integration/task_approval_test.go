//go:build integration

package integration

import (
	"net/http"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestTaskRestoreApprovalFlow(t *testing.T) {
	ts, s := newTaskHTTP(t)
	mustTask(t, s, "a1")
	mustTransition(t, s, "a1", task.ActionStart, task.TransitionOpts{})
	mustTransition(t, s, "a1", task.ActionSubmit, task.TransitionOpts{SubmissionID: "sub-a1"})
	mustTransition(t, s, "a1", task.ActionReject, task.TransitionOpts{Reason: "redo"})

	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/a1/approvals", "", nil)
	if code != http.StatusOK || body["status"] != "pending" {
		t.Fatalf("request approval = %d %v", code, body)
	}
	approvalID := body["approval_id"].(string)

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/approvals/"+approvalID+"/decide", `{"decision":"approved","comment":"ok"}`, nil)
	if code != http.StatusOK || body["status"] != "approved" {
		t.Fatalf("approve = %d %v", code, body)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/approvals/"+approvalID+"/decide", `{"decision":"approved"}`, nil)
	if code != http.StatusConflict {
		t.Fatalf("second decision = %d", code)
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/a1/restore", `{"approval_id":"`+approvalID+`"}`, nil)
	if code != http.StatusOK || body["status"] != "planned" {
		t.Fatalf("restore = %d %v", code, body)
	}

	mustTransition(t, s, "a1", task.ActionStart, task.TransitionOpts{})
	mustTransition(t, s, "a1", task.ActionSubmit, task.TransitionOpts{SubmissionID: "sub-a1b"})
	mustTransition(t, s, "a1", task.ActionReject, task.TransitionOpts{})
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/a1/approvals", "", nil)
	if code != http.StatusOK {
		t.Fatalf("request approval 2 = %d", code)
	}
	id2 := body["approval_id"].(string)
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/approvals/"+id2+"/decide", `{"decision":"rejected"}`, nil)
	if code != http.StatusOK {
		t.Fatalf("reject decision = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/a1/restore", `{"approval_id":"`+id2+`"}`, nil)
	if code != http.StatusConflict {
		t.Fatalf("restore with rejected approval = %d", code)
	}
}
