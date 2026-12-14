//go:build integration

// 16 section 10 L586: non-software projects ride the same workflow model -
// node types are configurable (free-form kind in the template, "task"
// default) and the approval gate keys only off node_type = "approval".
package integration

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestWorkflowCustomNodeTypes(t *testing.T) {
	s, db := newTaskStore(t)
	ctx := context.Background()
	owner := task.Actor{Type: "user", ID: "nt-owner"}
	uid := "01ARZ3NDEKTSV4RRFFQ69G5FBK"
	legacy := jsonRoundTrip(t, map[string]any{
		"project_id": "proj-nt",
		"title":      "Non-software project",
		"team_id":    "nt-team",
		"tasks":      []map[string]any{{"task_id": "nt-t1", "title": "Kickoff", "status": "planned"}},
	})
	if _, err := s.ImportProjectWorkflow(ctx, uid, legacy, owner); err != nil {
		t.Fatalf("import: %v", err)
	}
	def := jsonRoundTrip(t, map[string]any{
		"nodes": []map[string]any{
			{"node_key": "kickoff", "title": "Kickoff", "kind": "milestone"},
			{"node_key": "review", "title": "Review", "kind": ""},
			{"node_key": "signoff", "title": "Sign off", "kind": "approval", "config": map[string]any{"quorum": 1}},
		},
		"edges": []map[string]any{{"from": "kickoff", "to": "review"}, {"from": "review", "to": "signoff"}},
	})
	b, _ := json.Marshal(def)
	if _, err := s.UpsertWorkflowTemplate(ctx, "nt-tmpl", "nt-tmpl-key", "Non-software", "global", b, owner); err != nil {
		t.Fatalf("template: %v", err)
	}
	if _, err := s.PublishWorkflowTemplate(ctx, "nt-tmpl", 0, owner); err != nil {
		t.Fatalf("publish: %v", err)
	}
	inst, err := s.InstantiateProjectWorkflow(ctx, uid, "nt-tmpl", 0, owner)
	if err != nil {
		t.Fatalf("instantiate: %v", err)
	}
	want := map[string]string{"kickoff": "milestone", "review": "task", "signoff": "approval"}
	for key, typ := range want {
		var got string
		if err := db.QueryRowContext(ctx, "SELECT node_type FROM workflow_nodes WHERE instance_id = ? AND node_key = ?", inst.InstanceID, key).Scan(&got); err != nil {
			t.Fatalf("node %s: %v", key, err)
		}
		if got != typ {
			t.Fatalf("node %s type = %q, want %q", key, got, typ)
		}
	}
}
