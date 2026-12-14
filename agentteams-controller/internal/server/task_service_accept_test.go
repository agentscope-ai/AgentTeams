package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// serviceAcceptReader is the minimal TaskForgeReader the R1 accept projection
// needs: only the accepted execution row is read.
type serviceAcceptReader struct{ meta map[string][]byte }

func (r serviceAcceptReader) GetProjectMeta(context.Context, string) ([]byte, error) {
	return nil, errors.New("unused")
}
func (r serviceAcceptReader) GetTaskMeta(_ context.Context, taskID string) ([]byte, error) {
	data, ok := r.meta[taskID]
	if !ok {
		return nil, errors.New("not found")
	}
	return data, nil
}
func (r serviceAcceptReader) GetProjectRooms(context.Context, string) ([]byte, error) {
	return nil, errors.New("unused")
}
func (r serviceAcceptReader) PutProjectRoom(context.Context, string, []byte) (int, []byte, error) {
	return 0, nil, errors.New("unused")
}
func (r serviceAcceptReader) DeleteProjectRoom(context.Context, string, string) (int, []byte, error) {
	return 0, nil, errors.New("unused")
}
func (r serviceAcceptReader) GetProjectEvents(context.Context, string, int, string) ([]byte, error) {
	return nil, errors.New("unused")
}
func (r serviceAcceptReader) GetProjectHistory(context.Context, string) ([]byte, error) {
	return nil, errors.New("unused")
}

// The R1 gateway sends accept straight to the service, so the controller never
// runs the legacy review write path that queues the main-task closure. The
// accept projection must leave a durable main_task_ready intent once every
// node is accepted, otherwise the chain ends with accepted work and a main
// task that can never be completed.
func TestProjectServiceAcceptProjectionQueuesMainClosure(t *testing.T) {
	h, store, _, _ := taskPlanFixture(t)
	main := map[string]any{
		"task_id": "main", "task_kind": "main", "team_id": "alpha", "status": "in_progress", "room_id": "!task:test",
		"task_plan": map[string]any{"id": strings.Repeat("ab", 32), "actor_name": "lead-cr", "room_id": "!task:test"},
		"tasks": []any{
			map[string]any{"task_id": "exec-dev", "status": "completed", "submission_id": "sub-dev"},
			map[string]any{"task_id": "exec-qa", "status": "assigned", "assigned_to": "second-cr", "depends_on": []any{"exec-dev"}},
		},
	}
	putTask(store, "teams/alpha/shared/tasks/main/meta.json", main)
	const submission = "sub-qa"
	h.taskForgeReader = serviceAcceptReader{meta: map[string][]byte{
		"exec-qa": []byte(`{"status":"completed","submission_id":"` + submission + `","team_id":"alpha","main_task_id":"main"}`),
	}}
	h.taskForgeClaimsAudience = "agentteams-service"
	if err := h.ProjectServiceAccept(t.Context(), "exec-qa"); err != nil {
		t.Fatalf("accept projection: %v", err)
	}
	raw, _, err := h.taskState.ReadTask(t.Context(), "teams/alpha/shared/tasks/main/meta.json")
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if json.Unmarshal(raw, &saved) != nil {
		t.Fatal("projected main task unreadable")
	}
	nodes, _ := saved["tasks"].([]any)
	if len(nodes) != 2 {
		t.Fatalf("nodes = %v", nodes)
	}
	qa, _ := nodes[1].(map[string]any)
	if qa["status"] != "completed" || qa["submission_id"] != submission || qa["review_id"] != "service-accept:"+submission {
		t.Fatalf("accepted node was not projected: %v", qa)
	}
	intents := coordinationMap(saved, "task_notifications")
	ready := coordinationMap(intents, "ready")
	if ready == nil || coordinationString(coordinationMap(ready, "event"), "kind") != "main_task_ready" {
		t.Fatalf("accepted plan did not queue the main closure notification: %v", intents)
	}
	if ready["status"] != "queued" && ready["status"] != "pending" {
		t.Fatalf("closure intent status = %v", ready["status"])
	}
}
