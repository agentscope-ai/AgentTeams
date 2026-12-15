//go:build integration

// 16 section 10 L582 integration on a real (throwaway) seekdb: the
// approval-node gate (C5) end to end — a template with an approval node
// (quorum 2 + role list) is instantiated, the first decision enters the
// node, the quorum completes it, duplicates and settled decisions
// conflict, role-gated callers (including the team owner without a member
// row) are forbidden, viewers never reach the gate, and a single rejected
// vote blocks the node.
package integration

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestWorkflowApprovalGateE2E(t *testing.T) {
	s, db := newTaskStore(t)
	ctx := context.Background()
	owner := task.Actor{Type: "user", ID: "ap-owner"}

	newProject := func(key, team string) string {
		t.Helper()
		legacy := jsonRoundTrip(t, map[string]any{
			"project_id": key,
			"title":      "Approval gates",
			"team_id":    team,
			"tasks": []map[string]any{
				{"task_id": key + "-t1", "title": "Task one", "status": "planned"},
			},
		})
		rep, err := s.ImportProjectWorkflow(ctx, key, legacy, owner)
		if err != nil {
			t.Fatalf("import project %s: %v", key, err)
		}
		return rep.ProjectUID
	}
	newTemplate := func(id, name string, nodes []map[string]any, edges []map[string]any) {
		t.Helper()
		def := jsonRoundTrip(t, map[string]any{"nodes": nodes, "edges": edges})
		b, err := json.Marshal(def)
		if err != nil {
			t.Fatalf("marshal definition: %v", err)
		}
		if _, err := s.UpsertWorkflowTemplate(ctx, id, id+"-key", name, "global", b, owner); err != nil {
			t.Fatalf("upsert template %s: %v", id, err)
		}
		if _, err := s.PublishWorkflowTemplate(ctx, id, 0, owner); err != nil {
			t.Fatalf("publish template %s: %v", id, err)
		}
	}
	nodeState := func(instanceID, nodeKey string) (status string, version int64, config string) {
		t.Helper()
		var cfg string
		err := db.QueryRowContext(ctx,
			"SELECT status, version, COALESCE(config_json, '') FROM workflow_nodes WHERE instance_id = ? AND node_key = ?",
			instanceID, nodeKey).Scan(&status, &version, &cfg)
		if err != nil {
			t.Fatalf("node %s/%s: %v", instanceID, nodeKey, err)
		}
		return status, version, cfg
	}
	events := func(instanceID, eventType string) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM workflow_events WHERE instance_id = ? AND event_type = ?", instanceID, eventType).Scan(&n); err != nil {
			t.Fatalf("count events %s: %v", eventType, err)
		}
		return n
	}

	// --- Project 1: quorum 2 with roles [admin, reviewer] ---
	proj1 := newProject("ap-proj", "ap-team")
	newTemplate("ap-tmpl-1", "Two-vote approval", []map[string]any{
		{"node_key": "impl-1", "title": "Implement", "kind": "task"},
		{"node_key": "approve-1", "title": "Approve", "kind": "approval",
			"config": map[string]any{"quorum": 2, "roles": []string{"admin", "reviewer"}}},
	}, []map[string]any{{"from": "impl-1", "to": "approve-1"}})
	if _, err := s.ReplaceProjectACL(ctx, proj1, task.ACLUpdate{Members: []task.ACLMember{
		{PrincipalUID: "ap-admin", Role: "admin"},
		{PrincipalUID: "ap-rev", Role: "reviewer"},
		{PrincipalUID: "ap-view", Role: "viewer"},
	}}, owner, task.Caller{ActorType: "system", ActorID: "test"}, ""); err != nil {
		t.Fatalf("replace acl proj1: %v", err)
	}
	inst1, err := s.InstantiateProjectWorkflow(ctx, proj1, "ap-tmpl-1", 0, owner)
	if err != nil {
		t.Fatalf("instantiate proj1: %v", err)
	}
	st, ver, cfg := nodeState(inst1.InstanceID, "approve-1")
	if st != "planned" || ver != 1 {
		t.Fatalf("approve-1 baseline = (%q, %d), want (planned, 1)", st, ver)
	}
	if !containsQuorum2(cfg) {
		t.Fatalf("approve-1 config = %q, want the template's quorum-2 gate", cfg)
	}
	teamOwner := task.Caller{ActorType: "user", ActorID: "ap-owner", TeamUID: "ap-team", ProjectUID: proj1}
	admin := task.Caller{ActorType: "user", ActorID: "ap-admin", ProjectUID: proj1}
	rev := task.Caller{ActorType: "user", ActorID: "ap-rev", ProjectUID: proj1}

	// 1. The team owner has no member row: team access never satisfies a
	// configured role gate (L582 团队访问不计入角色门) -> 403, node untouched.
	if _, err := s.DecideWorkflowApproval(ctx, proj1, inst1.InstanceID, "approve-1", teamOwner, "approved", "", "req-0"); !errors.Is(err, task.ErrForbidden) {
		t.Fatalf("team owner role gate err = %v, want ErrForbidden", err)
	}
	if st, _, _ := nodeState(inst1.InstanceID, "approve-1"); st != "planned" {
		t.Fatalf("node after forbidden = %q, want planned (no write)", st)
	}

	// 2. First qualifying vote (admin member): enters the node, quorum 1/2.
	d, err := s.DecideWorkflowApproval(ctx, proj1, inst1.InstanceID, "approve-1", admin, "approved", "lgtm", "req-1")
	if err != nil {
		t.Fatalf("admin approve: %v", err)
	}
	if d.NodeStatus != "in_progress" {
		t.Fatalf("node after 1/2 = %q, want in_progress", d.NodeStatus)
	}
	if st, ver, _ := nodeState(inst1.InstanceID, "approve-1"); st != "in_progress" || ver != 2 {
		t.Fatalf("node after 1/2 = (%q, %d), want (in_progress, 2)", st, ver)
	}
	if n := events(inst1.InstanceID, "approval_started"); n != 1 {
		t.Fatalf("approval_started events = %d, want 1", n)
	}

	// 3. Same request id replayed -> duplicate (0054 unique), node unchanged.
	if _, err := s.DecideWorkflowApproval(ctx, proj1, inst1.InstanceID, "approve-1", admin, "approved", "again", "req-1"); !errors.Is(err, task.ErrApprovalDuplicate) {
		t.Fatalf("duplicate err = %v, want ErrApprovalDuplicate", err)
	}
	if st, ver, _ := nodeState(inst1.InstanceID, "approve-1"); st != "in_progress" || ver != 2 {
		t.Fatalf("node after dup = (%q, %d), want (in_progress, 2)", st, ver)
	}

	// 4. Second qualifying vote (reviewer member): quorum 2/2 completes.
	d, err = s.DecideWorkflowApproval(ctx, proj1, inst1.InstanceID, "approve-1", rev, "approved", "ok", "req-2")
	if err != nil {
		t.Fatalf("reviewer approve: %v", err)
	}
	if d.NodeStatus != "completed" {
		t.Fatalf("node after 2/2 = %q, want completed", d.NodeStatus)
	}
	if st, _, _ := nodeState(inst1.InstanceID, "approve-1"); st != "completed" {
		t.Fatalf("node after 2/2 = %q, want completed", st)
	}
	if n := events(inst1.InstanceID, "approval_passed"); n != 1 {
		t.Fatalf("approval_passed events = %d, want 1", n)
	}

	// 5. Any further decision on the settled node conflicts.
	if _, err := s.DecideWorkflowApproval(ctx, proj1, inst1.InstanceID, "approve-1", rev, "approved", "", "req-3"); !errors.Is(err, task.ErrApprovalSettled) {
		t.Fatalf("settled err = %v, want ErrApprovalSettled", err)
	}

	// --- Project 2: quorum 1, no role gate ---
	proj2 := newProject("ap-proj2", "ap-team2")
	newTemplate("ap-tmpl-2", "Single approval", []map[string]any{
		{"node_key": "approve-2", "title": "Approve", "kind": "approval", "config": map[string]any{"quorum": 1}},
	}, nil)
	if _, err := s.ReplaceProjectACL(ctx, proj2, task.ACLUpdate{Members: []task.ACLMember{
		{PrincipalUID: "ap-member2", Role: "member"},
		{PrincipalUID: "ap-view2", Role: "viewer"},
	}}, owner, task.Caller{ActorType: "system", ActorID: "test"}, ""); err != nil {
		t.Fatalf("replace acl proj2: %v", err)
	}
	inst2, err := s.InstantiateProjectWorkflow(ctx, proj2, "ap-tmpl-2", 0, owner)
	if err != nil {
		t.Fatalf("instantiate proj2: %v", err)
	}
	member2 := task.Caller{ActorType: "user", ActorID: "ap-member2", ProjectUID: proj2}
	view2 := task.Caller{ActorType: "user", ActorID: "ap-view2", ProjectUID: proj2}

	// 6. A viewer (Read only) is rejected before any write (reviewing is a
	// write act, >= AccessWrite).
	if _, err := s.DecideWorkflowApproval(ctx, proj2, inst2.InstanceID, "approve-2", view2, "approved", "", "req-v"); !errors.Is(err, task.ErrForbidden) {
		t.Fatalf("viewer err = %v, want ErrForbidden", err)
	}
	if st, _, _ := nodeState(inst2.InstanceID, "approve-2"); st != "planned" {
		t.Fatalf("node after viewer 403 = %q, want planned", st)
	}

	// 7. One rejected vote (any Write, no role gate) blocks the node.
	d, err = s.DecideWorkflowApproval(ctx, proj2, inst2.InstanceID, "approve-2", member2, "rejected", "needs rework", "req-b")
	if err != nil {
		t.Fatalf("member2 reject: %v", err)
	}
	if d.NodeStatus != "blocked" {
		t.Fatalf("node after reject = %q, want blocked", d.NodeStatus)
	}
	if n := events(inst2.InstanceID, "approval_rejected"); n != 1 {
		t.Fatalf("approval_rejected events = %d, want 1", n)
	}
}

// containsQuorum2 reports whether the stored config carries quorum 2
// (config_json may render keys in any order).
func containsQuorum2(cfg string) bool {
	var m map[string]any
	if err := json.Unmarshal([]byte(cfg), &m); err != nil {
		return false
	}
	q, _ := m["quorum"].(float64)
	return q == 2
}
