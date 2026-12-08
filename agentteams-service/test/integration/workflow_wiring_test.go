//go:build integration

package integration

import (
	"context"
	"net/http"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// TestWorkflowWiringB25 covers 16 section 4.9 wiring (B25, closes the three
// B11 leftovers):
//   - projects.workflow_instance_id is stamped on the /sync (import) path
//   - synced task rows carry workflow_instance_id + workflow_node_key
//   - loops carry the instance + node link at creation (and ListLoops scans
//     the new columns)
//   - the workstream events API is team-partitioned (cross-team and empty
//     caller are 404) and keyset-paginated
func TestWorkflowWiringB25(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	uid := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	sys := map[string]string{"X-Atf-Actor-Type": "system", "X-Atf-Actor": "importer"}

	// 1. /sync creates the project instance and imports the fixture tasks;
	// the projects row and every task row must carry the link.
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/workflows/"+uid+"/sync?tasks=1", legacyProjectJSON, sys)
	if code != http.StatusOK {
		t.Fatalf("sync = %d %v", code, body)
	}
	instanceID, _ := body["instance_id"].(string)
	if instanceID == "" {
		t.Fatalf("sync report missing instance_id: %v", body)
	}
	var linked string
	if err := s.DB.QueryRowContext(ctx, "SELECT COALESCE(workflow_instance_id,'') FROM projects WHERE project_uid = ?", uid).Scan(&linked); err != nil {
		t.Fatalf("projects link: %v", err)
	}
	if linked != instanceID {
		t.Fatalf("projects.workflow_instance_id = %q, want %q", linked, instanceID)
	}
	var linkedTasks int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE project_uid = ? AND workflow_instance_id = ? AND workflow_node_key = id", uid, instanceID).Scan(&linkedTasks); err != nil {
		t.Fatalf("task link count: %v", err)
	}
	if linkedTasks != 3 {
		t.Fatalf("linked tasks = %d, want 3", linkedTasks)
	}

	// 2. The F2 backfill created team-a's workstream under the same import;
	// a loop attached to task w1 links to the instance + w1's node.
	loop := &task.Loop{ProjectUID: uid, TeamUID: "team-a", Name: "wiring loop", TaskID: "w1"}
	created, err := s.CreateLoop(ctx, loop, task.Actor{Type: "system", ID: "admin"})
	if err != nil {
		t.Fatalf("create loop: %v", err)
	}
	if created.WorkflowInstanceID != instanceID || created.WorkflowNodeKey != "w1" {
		t.Fatalf("loop link = %q/%q, want %q/w1", created.WorkflowInstanceID, created.WorkflowNodeKey, instanceID)
	}
	lst, err := s.ListLoops(ctx, uid, "team-a", "", "", "", 0)
	if err != nil {
		t.Fatalf("list loops: %v", err)
	}
	if len(lst) != 1 || lst[0].WorkflowInstanceID != instanceID || lst[0].WorkflowNodeKey != "w1" {
		t.Fatalf("list loops = %+v", lst)
	}

	// 3. Workstream events API: the owning team sees its own timeline; a
	// foreign team, an empty caller, and a missing workstream are all 404
	// (fail-closed, existence hidden).
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/workstreams/"+uid+"/team-a/events?caller_team_uid=team-a", "", nil)
	if code != http.StatusOK {
		t.Fatalf("workstream events = %d %v", code, body)
	}
	evs, _ := body["events"].([]any)
	if len(evs) < 1 || evs[0].(map[string]any)["event_type"] != "workstream_created" {
		t.Fatalf("workstream events = %v", body)
	}
	if body["next_cursor"].(float64) < 1 {
		t.Fatalf("next_cursor = %v", body)
	}
	code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/workstreams/"+uid+"/team-a/events?caller_team_uid=team-x", "", nil)
	if code != http.StatusNotFound {
		t.Fatalf("foreign team = %d, want 404", code)
	}
	code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/workstreams/"+uid+"/team-a/events", "", nil)
	if code != http.StatusNotFound {
		t.Fatalf("empty caller = %d, want 404", code)
	}
	code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/workstreams/"+uid+"/team-zz/events?caller_team_uid=team-zz", "", nil)
	if code != http.StatusNotFound {
		t.Fatalf("missing workstream = %d, want 404", code)
	}

	// 4. Keyset pagination: past the only seq the fresh workstream is empty.
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/workstreams/"+uid+"/team-a/events?caller_team_uid=team-a&cursor=1", "", nil)
	if code != http.StatusOK {
		t.Fatalf("cursor events = %d %v", code, body)
	}
	if evs, _ := body["events"].([]any); len(evs) != 0 {
		t.Fatalf("cursor events = %v", body)
	}
}

// TestWorkflowWiringLazyProject covers the U6 lazy path: the first task
// created for a project dispatch team generates the project instance in the
// same transaction and stamps the projects row link.
func TestWorkflowWiringLazyProject(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	project := task.NewID()
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "wiring-lazy", Name: "Wiring lazy", OwnerScope: "team", OwnerTeamID: "team-lazy"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	id := task.NewID()
	if _, err := s.Create(ctx, &task.Task{ID: id, ProjectUID: project, TeamID: "team-lazy", Title: "lazy task"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	var linked string
	if err := s.DB.QueryRowContext(ctx, "SELECT COALESCE(workflow_instance_id,'') FROM projects WHERE project_uid = ?", project).Scan(&linked); err != nil {
		t.Fatalf("projects link: %v", err)
	}
	if linked == "" {
		t.Fatalf("lazy path left projects.workflow_instance_id empty")
	}
	// The task is linked to the team WORKSTREAM instance (the lazy path's
	// unit of work), whose parent is the project default instance on the
	// projects row — not to the project instance itself.
	var wsInst, wsParent string
	if err := s.DB.QueryRowContext(ctx, "SELECT instance_id, parent_instance_id FROM workflow_instances WHERE project_uid = ? AND scope = 'workstream' AND team_uid = ? AND instance_key = ?", project, "team-lazy", "team-team-lazy").Scan(&wsInst, &wsParent); err != nil {
		t.Fatalf("workstream instance: %v", err)
	}
	var inst, node string
	if err := s.DB.QueryRowContext(ctx, "SELECT workflow_instance_id, workflow_node_key FROM tasks WHERE id = ?", id).Scan(&inst, &node); err != nil {
		t.Fatalf("task link: %v", err)
	}
	if inst != wsInst || node != id {
		t.Fatalf("task link = %q/%q, want workstream %q/%q", inst, node, wsInst, id)
	}
	if wsParent != linked {
		t.Fatalf("workstream parent = %q, want project link %q", wsParent, linked)
	}
}
