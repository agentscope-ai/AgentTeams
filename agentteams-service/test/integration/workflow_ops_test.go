//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestWorkflowOpsHTTP(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	uid := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	code, _ := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/workflows/"+uid+"/sync", legacyProjectJSON, nil)
	if code != http.StatusOK {
		t.Fatalf("sync = %d", code)
	}

	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/workflows/"+uid+"/checkpoints", `{"kind":"manual","name":"cp1","state":{"x":1}}`, nil)
	if code != http.StatusOK || body["seq"].(float64) != 1 {
		t.Fatalf("checkpoint1 = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/workflows/"+uid+"/checkpoints", `{"kind":"auto","state":{"x":2}}`, nil)
	if code != http.StatusOK || body["seq"].(float64) != 2 {
		t.Fatalf("checkpoint2 = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/workflows/"+uid+"/checkpoints", "", nil)
	if code != http.StatusOK {
		t.Fatalf("list checkpoints = %d", code)
	}
	if cps, _ := body["checkpoints"].([]any); len(cps) != 2 {
		t.Fatalf("checkpoints = %v", body["checkpoints"])
	}

	// C5 approval gate (16 section 10 L582): the endpoint is fail-closed -
	// it requires a real approval node in an open state and a reviewer with
	// project write access. Seed both via the store so the HTTP calls below
	// exercise the live gate (a vote on a missing or settled node is 409).
	system := task.Actor{Type: "system", ID: "ops-svc"}
	apDef := jsonRoundTrip(t, map[string]any{
		"nodes": []map[string]any{
			{"node_key": "n0", "title": "Work", "kind": "task"},
			{"node_key": "n1", "title": "Approve", "kind": "approval"},
		},
		"edges": []map[string]any{{"from": "n0", "to": "n1"}},
	})
	apBytes, _ := json.Marshal(apDef)
	if _, err := s.UpsertWorkflowTemplate(ctx, "tpl-ap", "tpl-ap-key", "Approval ops", "global", apBytes, system); err != nil {
		t.Fatalf("template: %v", err)
	}
	if _, err := s.PublishWorkflowTemplate(ctx, "tpl-ap", 0, system); err != nil {
		t.Fatalf("publish template: %v", err)
	}
	if _, err := s.InstantiateProjectWorkflow(ctx, uid, "tpl-ap", 0, system); err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	if _, err := s.ReplaceProjectACL(ctx, uid, task.ACLUpdate{Members: []task.ACLMember{{PrincipalUID: "u1", Role: "admin"}}}, system, task.Caller{ActorType: "system", ActorID: "ops-svc"}, ""); err != nil {
		t.Fatalf("acl: %v", err)
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/workflows/"+uid+"/approvals", `{"node_key":"n1","decision":"approved","comment":"ok"}`, map[string]string{"X-Atf-Actor": "u1"})
	if code != http.StatusOK || body["decision"] != "approved" {
		t.Fatalf("approval = %d %v", code, body)
	}
	// Fail-closed gate: a vote on a node that does not exist is a conflict,
	// and a re-vote on the now-settled node (default quorum 1) is too.
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/workflows/"+uid+"/approvals", `{"node_key":"nope","decision":"approved"}`, map[string]string{"X-Atf-Actor": "u1"})
	if code != http.StatusConflict {
		t.Fatalf("missing node = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/workflows/"+uid+"/approvals", `{"node_key":"n1","decision":"approved"}`, map[string]string{"X-Atf-Actor": "u1"})
	if code != http.StatusConflict {
		t.Fatalf("settled re-vote = %d", code)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/workflows/"+uid+"/approvals", "", nil)
	if code != http.StatusOK {
		t.Fatalf("list approvals = %d", code)
	}
	if as, _ := body["approvals"].([]any); len(as) != 1 {
		t.Fatalf("approvals = %v", body["approvals"])
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/workflows/"+uid+"/approvals", `{"node_key":"n1","decision":"maybe"}`, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("bad decision = %d", code)
	}

	admin := aclHeaders("system", "controller", "")
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/workflows/templates", `{"template_id":"tpl1","key":"k1","name":"T","scope":"global","definition":{"nodes":[]}}`, admin)
	if code != http.StatusOK || body["version"].(float64) != 1 {
		t.Fatalf("template v1 = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/workflows/templates", `{"template_id":"tpl1","key":"k1","name":"T","scope":"global","definition":{"nodes":[1]}}`, admin)
	if code != http.StatusOK || body["version"].(float64) != 2 {
		t.Fatalf("template v2 = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/workflows/templates", "", nil)
	if code != http.StatusOK {
		t.Fatalf("list templates = %d", code)
	}
	if ts2, _ := body["templates"].([]any); len(ts2) != 2 {
		t.Fatalf("templates = %v", body["templates"])
	}

	code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/workflows/01ARZ3NDEKTSV4RRFFQ69G5FZZ/checkpoints", "", nil)
	if code != http.StatusNotFound {
		t.Fatalf("unknown workflow = %d", code)
	}
}
