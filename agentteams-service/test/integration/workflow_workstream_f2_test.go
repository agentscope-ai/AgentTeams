//go:build integration

// F2 integration: workstream lifecycle on a real (throwaway) seekdb —
// import backfill (U6), lazy generation (U6), team-partition reads
// (cross-team 404, owner sees all), subworkflow aggregation, and the
// project view carrying the workstream aggregation nodes.
package integration

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// jsonRoundTrip normalizes Go map literals into the shape the legacy import
// expects (nested arrays decode as []any, as they do from real JSON files).
func jsonRoundTrip(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json round trip: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("json round trip: %v", err)
	}
	return m
}

func TestWorkstreamLifecycle(t *testing.T) {
	s, _ := newTaskStore(t)
	ctx := context.Background()
	actor := task.Actor{Type: "user", ID: "f2-owner"}

	// 1. Legacy import with an owner team backfills the workstream
	// instance + subworkflow node (U6 import backfill).
	legacy := jsonRoundTrip(t, map[string]any{
		"project_id": "f2-proj",
		"title":      "F2 project",
		"team_id":    "f2-team",
		"tasks": []map[string]any{
			{"task_id": "f2-t1", "title": "Task one", "status": "planned"},
			{"task_id": "f2-t2", "title": "Task two", "status": "planned", "depends_on": []string{"f2-t1"}},
		},
	})
	rep, err := s.ImportProjectWorkflow(ctx, "f2-proj", legacy, actor)
	if err != nil {
		t.Fatalf("import project: %v", err)
	}
	if !rep.WorkstreamCreated {
		t.Fatalf("import report = %+v, want WorkstreamCreated", rep)
	}
	proj := rep.ProjectUID

	// 2. The project view carries the subworkflow aggregation node
	// (pending: the workstream instance has no nodes yet).
	view, err := s.GetProjectWorkflow(ctx, proj)
	if err != nil {
		t.Fatalf("project workflow: %v", err)
	}
	found := false
	for _, n := range view.Nodes {
		if n.NodeKey == "team-f2-team" {
			found = true
			if n.Status != "pending" {
				t.Fatalf("subworkflow status = %q, want pending", n.Status)
			}
		}
	}
	if !found {
		t.Fatalf("subworkflow node missing from %+v", view.Nodes)
	}
	if len(view.Next) != 1 || view.Next[0] != "f2-t1" {
		t.Fatalf("next = %+v, want [f2-t1]", view.Next)
	}

	// 3. Team-partition reads: the owning team reads; cross-team is 404.
	ws, err := s.GetWorkstreamInstance(ctx, proj, "f2-team", "f2-team")
	if err != nil {
		t.Fatalf("own-team read: %v", err)
	}
	if ws.TeamID != "f2-team" || ws.ParentInstanceID != view.InstanceID {
		t.Fatalf("ws = %+v, want team f2-team under %s", ws, view.InstanceID)
	}
	if _, err := s.GetWorkstreamInstance(ctx, proj, "f2-team", "other-team"); !errors.Is(err, task.ErrNotFound) {
		t.Fatalf("cross-team read err = %v, want ErrNotFound", err)
	}
	if _, err := s.GetWorkstreamInstance(ctx, proj, "f2-team", ""); !errors.Is(err, task.ErrNotFound) {
		t.Fatalf("empty-caller read err = %v, want ErrNotFound", err)
	}

	// 4. U6 lazy generation: the first A1 task for a second dispatch team
	// creates that team's workstream in the same transaction.
	second := task.NewID()
	created2, err := s.Create(ctx, &task.Task{ID: second, ProjectUID: proj, TeamID: "f2-team2", Title: "second team task"}, actor)
	if err != nil {
		t.Fatalf("create team2 task: %v", err)
	}
	// A1 (16 section 4.9): the task row carries the back-link to its
	// workstream node, set in the same transaction as the lazy creation.
	if created2.WorkflowInstanceID == "" || created2.WorkflowNodeKey != second {
		t.Fatalf("create link = (%q, %q), want (non-empty, %s)", created2.WorkflowInstanceID, created2.WorkflowNodeKey, second)
	}
	ownerList, err := s.ListProjectWorkstreams(ctx, proj, "f2-team")
	if err != nil {
		t.Fatalf("owner list: %v", err)
	}
	if len(ownerList) != 1 || ownerList[0].TeamID != "f2-team" {
		t.Fatalf("owner-team caller without all-access = %+v, want only f2-team", ownerList)
	}
	allList, err := s.ListProjectWorkstreams(ctx, proj, "f2-team", true)
	if err != nil {
		t.Fatalf("all-access list: %v", err)
	}
	if len(allList) != 2 {
		t.Fatalf("all-access list = %+v, want 2", allList)
	}
	memberList, err := s.ListProjectWorkstreams(ctx, proj, "f2-team2")
	if err != nil {
		t.Fatalf("member list: %v", err)
	}
	if len(memberList) != 1 || memberList[0].TeamID != "f2-team2" {
		t.Fatalf("member list = %+v, want only f2-team2", memberList)
	}
	if _, err := s.ListProjectWorkstreams(ctx, proj, ""); !errors.Is(err, task.ErrNotFound) {
		t.Fatalf("empty-caller list err = %v, want ErrNotFound", err)
	}
	// The owner team is not implicitly all-seeing: only the project
	// owner/admin (allAccess) reads the other team's workstream.
	if _, err := s.GetWorkstreamInstance(ctx, proj, "f2-team2", "f2-team"); !errors.Is(err, task.ErrNotFound) {
		t.Fatalf("owner team read team2 err = %v, want ErrNotFound", err)
	}
	if _, err := s.GetWorkstreamInstance(ctx, proj, "f2-team2", "f2-team", true); err != nil {
		t.Fatalf("project admin reads team2: %v", err)
	}
	if _, err := s.GetWorkstreamInstance(ctx, proj, "f2-team2", "f2-team2"); err != nil {
		t.Fatalf("team2 reads own: %v", err)
	}

	// 5. Aggregation: the subworkflow node status follows the child
	// workstream's node statuses (pending -> in_progress -> completed ->
	// blocked), while the project five-tuple stays task-only.
	ws2, err := s.GetWorkstreamInstance(ctx, proj, "f2-team2", "f2-team2")
	if err != nil {
		t.Fatalf("team2 workstream: %v", err)
	}
	// A1: the lazy task from step 4 is the workstream's real node, joined
	// by (instance_id, node_key) with no FK (16 L426).
	var nodeStatus, nodeType, nodeTaskID string
	if err := s.DB.QueryRowContext(ctx, "SELECT status, node_type, task_id FROM workflow_nodes WHERE instance_id = ? AND node_key = ?", ws2.InstanceID, second).Scan(&nodeStatus, &nodeType, &nodeTaskID); err != nil {
		t.Fatalf("task node row: %v", err)
	}
	if nodeStatus != "planned" || nodeType != "task" || nodeTaskID != second {
		t.Fatalf("task node = (%q, %q, %q), want (planned, task, %s)", nodeStatus, nodeType, nodeTaskID, second)
	}
	subStatus := func() string {
		v, err := s.GetProjectWorkflow(ctx, proj)
		if err != nil {
			t.Fatalf("project workflow: %v", err)
		}
		for _, n := range v.Nodes {
			if n.NodeKey == "team-f2-team2" {
				return n.Status
			}
		}
		t.Fatalf("subworkflow node team-f2-team2 missing")
		return ""
	}
	if got := subStatus(); got != "pending" {
		t.Fatalf("planned task -> %q, want pending", got)
	}
	// Real task transitions drive the node status (16 section 10 L578:
	// node state and task state update in the same transaction) and the
	// derived subworkflow status.
	if _, err := s.Transition(ctx, second, task.ActionStart, actor, task.TransitionOpts{}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if got := subStatus(); got != "in_progress" {
		t.Fatalf("started task -> %q, want in_progress", got)
	}
	if _, err := s.Transition(ctx, second, task.ActionSubmit, actor, task.TransitionOpts{SubmissionID: "sub-f2-1"}); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if got := subStatus(); got != "in_progress" {
		t.Fatalf("submitted task -> %q, want in_progress", got)
	}
	if _, err := s.Transition(ctx, second, task.ActionAccept, actor, task.TransitionOpts{}); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if got := subStatus(); got != "completed" {
		t.Fatalf("accepted task -> %q, want completed", got)
	}
	third := task.NewID()
	if _, err := s.Create(ctx, &task.Task{ID: third, ProjectUID: proj, TeamID: "f2-team2", Title: "second team task 2"}, actor); err != nil {
		t.Fatalf("create team2 task 2: %v", err)
	}
	if _, err := s.Transition(ctx, third, task.ActionCancel, actor, task.TransitionOpts{Reason: "e2e cancellation"}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if got := subStatus(); got != "blocked" {
		t.Fatalf("cancelled task -> %q, want blocked", got)
	}
	// The five-tuple next is still task-only (no subworkflow candidates).
	v, err := s.GetProjectWorkflow(ctx, proj)
	if err != nil {
		t.Fatalf("project workflow: %v", err)
	}
	if len(v.Next) != 1 || v.Next[0] != "f2-t1" {
		t.Fatalf("next after workstream work = %+v, want [f2-t1]", v.Next)
	}

	// 6. The event timeline records each workstream creation on its own
	// instance (F1 keeps the project-instance timeline semantics; the
	// public workstream event API is a follow-up).
	var eventCount int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflow_events WHERE event_type = 'workstream_created' AND instance_id IN (SELECT instance_id FROM workflow_instances WHERE project_uid = ? AND scope = 'workstream')", proj).Scan(&eventCount); err != nil {
		t.Fatalf("workstream events: %v", err)
	}
	if eventCount != 2 {
		t.Fatalf("workstream_created events = %d, want 2", eventCount)
	}

	// 7. Re-import is idempotent: no duplicate workstream, no re-event.
	legacy2 := jsonRoundTrip(t, map[string]any{
		"project_id": "f2-proj",
		"title":      "F2 project",
		"team_id":    "f2-team",
		"tasks":      []map[string]any{{"task_id": "f2-t1", "title": "Task one", "status": "planned"}},
	})
	rep2, err := s.ImportProjectWorkflow(ctx, "f2-proj", legacy2, actor)
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if rep2.WorkstreamCreated {
		t.Fatalf("re-import created a second workstream: %+v", rep2)
	}
	// The owner team alone is no longer implicitly all-seeing (project ACL):
	// read the project-wide list with the owner/admin all-access flag so the
	// idempotency check still asserts that the total stays at two.
	list, err := s.ListProjectWorkstreams(ctx, proj, "f2-team", true)
	if err != nil {
		t.Fatalf("final list: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("final list = %+v, want 2", list)
	}
}
