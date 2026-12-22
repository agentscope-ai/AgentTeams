package server

import (
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"net/http/httptest"
	"testing"
)

func TestUnboundTaskArchiveLifecycle(t *testing.T) {
	h, store, _, _ := taskPlanFixture(t)
	h.archives = &TaskRoomArchiveHandler{}
	key := "teams/alpha/shared/tasks/main/meta.json"
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	call := func(action string, c *authpkg.CallerIdentity, code int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/v1/tasks/main/"+action+"?team=alpha", nil)
		r.SetPathValue("id", "main")
		w := httptest.NewRecorder()
		h.unboundTaskAction(action)(w, withCaller(r, c))
		if w.Code != code {
			t.Fatalf("%s: %d %s", action, w.Code, w.Body.String())
		}
	}
	call("archive", admin, 409)
	task := map[string]any{"task_id": "main", "task_kind": "main", "status": "cancelled", "team_id": "alpha", "source_room_id": "!source:test", "room_id": "!real:test"}
	putTask(store, key, task)
	call("archive", admin, 409)
	delete(task, "room_id")
	putTask(store, key, task)
	call("archive", &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "worker-cr", Team: "alpha"}, 403)
	call("delete", admin, 409)
	for _, action := range []string{"archive", "archive", "unarchive", "archive", "delete"} {
		call(action, admin, 200)
		rows, err := h.appendMainTasks(t.Context(), nil, []string{"teams/alpha/shared/projects/"}, nil, "alpha")
		if err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{"active", "archived"} {
			got := (taskQuery{mode: mode, limit: 50}).page(rows, nil, 0)["total"]
			want := 0
			if action != "delete" && ((mode == "archived") == (action == "archive")) {
				want = 1
			}
			if got != want {
				t.Fatalf("%s %s total=%v want %d", action, mode, got, want)
			}
		}
	}
}
