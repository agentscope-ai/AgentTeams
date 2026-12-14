// F1 unit tests: the five-tuple projection (pure, mirrors the controller's
// buildWorkflow reference semantics), the team-scoped read (404 hides
// cross-team existence) and the event timeline keyset pagination.
package task

import (
	"testing"
)

// Basic DAG: a parent (a) never enters next (C8), a subtask with no deps
// (b) is ready, and dependency-gated nodes stay out.
func TestProjectWorkflowViewBasicDAG(t *testing.T) {
	facts := WorkflowViewFacts{
		ProjectKey: "proj-1", Title: "Project One", Status: "active",
		PlanType: "task", TeamID: "team-a", Mode: "standard",
		Nodes: []viewNodeFacts{
			{NodeKey: "a", Title: "A", State: "planned"},
			{NodeKey: "b", Title: "B", State: "planned", ParentTaskID: "a"},
			{NodeKey: "c", Title: "C", State: "planned"},
			{NodeKey: "d", Title: "D", State: "assigned", Assignee: "w1"},
		},
		Edges: []WorkflowViewEdge{
			{Source: "a", Target: "c"},
			{Source: "b", Target: "d"},
		},
	}
	nodes, edges, next, interrupts, values := ProjectWorkflowView(facts)
	if len(nodes) != 4 || nodes[0].ID != "a" || nodes[0].Status != "pending" {
		t.Fatalf("nodes = %+v", nodes)
	}
	if nodes[1].ParentTaskID != "a" {
		t.Fatalf("b.parent = %q, want a", nodes[1].ParentTaskID)
	}
	if nodes[3].Status != "delegated" || nodes[3].Assignee != "w1" {
		t.Fatalf("d = %+v", nodes[3])
	}
	if len(edges) != 2 || edges[0].Source != "a" || edges[0].Target != "c" {
		t.Fatalf("edges = %+v", edges)
	}
	if len(next) != 1 || next[0] != "b" {
		t.Fatalf("next = %v, want [b] (parent a excluded, c/d dep-gated)", next)
	}
	if len(interrupts) != 0 {
		t.Fatalf("interrupts = %+v, want none", interrupts)
	}
	if values.TaskCount["pending"] != 3 || values.TaskCount["delegated"] != 1 {
		t.Fatalf("task_count = %v", values.TaskCount)
	}
	if values.ProjectID != "proj-1" || values.TeamID != "team-a" || values.Mode != "standard" {
		t.Fatalf("values = %+v", values)
	}
}

// Legacy raw statuses keep the file-mode next semantics: raw "pending" and
// "delegated" map to planned/assigned but are NOT next candidates.
func TestProjectWorkflowViewLegacyRawStatusNotReady(t *testing.T) {
	facts := WorkflowViewFacts{
		ProjectKey: "p", Status: "active",
		Nodes: []viewNodeFacts{
			{NodeKey: "x", Title: "X", State: "planned", LegacyStatus: "pending"},
			{NodeKey: "y", Title: "Y", State: "assigned", LegacyStatus: "delegated"},
			{NodeKey: "z", Title: "Z", State: "planned", LegacyStatus: "planned"},
		},
	}
	_, _, next, _, _ := ProjectWorkflowView(facts)
	if len(next) != 1 || next[0] != "z" {
		t.Fatalf("next = %v, want [z] only", next)
	}
}

// Paused project: no next, a project interrupt with the HumanInterrupt
// shape (action request, config, description) and blocked/cancelled tasks
// both surface value "blocked" (reference quirk).
func TestProjectWorkflowViewPausedProject(t *testing.T) {
	facts := WorkflowViewFacts{
		ProjectKey: "p", Status: "paused", PauseReason: "budget",
		Nodes: []viewNodeFacts{
			{NodeKey: "a", Title: "A", State: "blocked"},
			{NodeKey: "b", Title: "B", State: "cancelled"},
			{NodeKey: "c", Title: "C", State: "planned"},
		},
	}
	_, _, next, interrupts, _ := ProjectWorkflowView(facts)
	if len(next) != 0 {
		t.Fatalf("next = %v, want none for a paused project", next)
	}
	if len(interrupts) != 3 {
		t.Fatalf("interrupts = %+v, want 3", interrupts)
	}
	if interrupts[0].ID != "a" || interrupts[0].Value != "blocked" {
		t.Fatalf("interrupts[0] = %+v", interrupts[0])
	}
	if interrupts[1].ID != "b" || interrupts[1].Value != "blocked" {
		t.Fatalf("interrupts[1] = %+v (cancelled must be value blocked)", interrupts[1])
	}
	pj := interrupts[2]
	if pj.ID != "project" || pj.Value != "paused" {
		t.Fatalf("project interrupt = %+v", pj)
	}
	if pj.ActionRequest == nil || pj.ActionRequest.Action != "resume" || pj.ActionRequest.Args["project_id"] != "p" {
		t.Fatalf("action_request = %+v", pj.ActionRequest)
	}
	if pj.Config == nil || !pj.Config.AllowAccept || pj.Config.AllowIgnore || pj.Config.AllowRespond || pj.Config.AllowEdit {
		t.Fatalf("config = %+v", pj.Config)
	}
	if pj.Description != "project is paused: budget" {
		t.Fatalf("description = %q", pj.Description)
	}
}
