//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

const legacyProjectJSON = `{
  "project_id": "proj-legacy-1",
  "title": "Legacy project",
  "status": "active",
  "team_id": "team-a",
  "tasks": [
    {"task_id": "w1", "title": "A", "status": "pending", "depends_on": []},
    {"task_id": "w2", "title": "B", "status": "delegated", "depends_on": ["w1"]},
    {"task_id": "w3", "title": "C", "status": "submitted", "depends_on": ["w2", "missing"]}
  ]
}`

func legacyMap(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("legacy json: %v", err)
	}
	return m
}

func TestWorkflowImport(t *testing.T) {
	ctx := context.Background()
	s, work := newTaskStore(t)
	uid := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	actor := task.Actor{Type: "system", ID: task.NewID()}

	rep, err := s.ImportProjectWorkflow(ctx, uid, legacyMap(t, legacyProjectJSON), actor)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if !rep.InstanceCreated || rep.Tasks != 3 || rep.Nodes != 3 || rep.Edges != 2 || rep.Skipped != 1 {
		t.Fatalf("report = %+v", rep)
	}
	// F2: a legacy project with an owner team backfills the workstream
	// instance + subworkflow aggregation node in the same import.
	if !rep.WorkstreamCreated {
		t.Fatalf("report = %+v, want WorkstreamCreated", rep)
	}

	view, err := s.GetProjectWorkflow(ctx, uid)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if view.Status != "active" || len(view.Nodes) != 4 || len(view.Edges) != 2 {
		t.Fatalf("view = %+v", view)
	}
	statuses := map[string]string{}
	for _, n := range view.Nodes {
		statuses[n.NodeKey] = n.Status
	}
	// The subworkflow aggregation node derives pending (the workstream
	// instance carries no task nodes yet).
	if statuses["w1"] != "planned" || statuses["w2"] != "assigned" || statuses["w3"] != "submitted" || statuses["team-team-a"] != "pending" {
		t.Fatalf("node statuses = %v", statuses)
	}

	rep2, err := s.ImportProjectWorkflow(ctx, uid, legacyMap(t, legacyProjectJSON), actor)
	if err != nil {
		t.Fatalf("reimport: %v", err)
	}
	if rep2.InstanceCreated || rep2.Nodes != 3 || rep2.Edges != 2 {
		t.Fatalf("reimport report = %+v", rep2)
	}
	if rep2.WorkstreamCreated {
		t.Fatalf("reimport created a second workstream: %+v", rep2)
	}
	var events int
	if err := work.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflow_events WHERE instance_id = ?", rep.InstanceID).Scan(&events); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if events != 1 {
		t.Fatalf("events = %d", events)
	}

	changed := legacyMap(t, legacyProjectJSON)
	tasks := changed["tasks"].([]any)
	t1 := tasks[0].(map[string]any)
	t1["status"] = "completed"
	t3 := tasks[2].(map[string]any)
	t3["depends_on"] = []any{}
	rep3, err := s.ImportProjectWorkflow(ctx, uid, changed, actor)
	if err != nil {
		t.Fatalf("changed import: %v", err)
	}
	if rep3.Edges != 1 {
		t.Fatalf("changed edges = %d", rep3.Edges)
	}
	view, err = s.GetProjectWorkflow(ctx, uid)
	if err != nil {
		t.Fatalf("get changed: %v", err)
	}
	for _, n := range view.Nodes {
		if n.NodeKey == "w1" && n.Status != "completed" {
			t.Fatalf("w1 status = %s", n.Status)
		}
	}
	if len(view.Edges) != 1 || view.Edges[0].From != "w1" || view.Edges[0].To != "w2" {
		t.Fatalf("edges = %+v", view.Edges)
	}

	var name string
	if err := work.QueryRowContext(ctx, "SELECT name FROM projects WHERE project_uid = ?", uid).Scan(&name); err != nil {
		t.Fatalf("project row: %v", err)
	}
	var aliasUID string
	if err := work.QueryRowContext(ctx, "SELECT project_uid FROM project_aliases WHERE alias_key = ?", "proj-legacy-1").Scan(&aliasUID); err != nil || aliasUID != uid {
		t.Fatalf("alias = %q %v", aliasUID, err)
	}
}
