package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestLeaderRoomInputChecksRegisteredLeaderRoomAndHuman(t *testing.T) {
	store := ossfake.NewMemory()
	team := teamWithRoster("alpha")
	team.Status.TeamRoomID = "!alpha:test"
	team.Spec.WorkerMembers = []v1beta1.TeamWorkerRef{{Name: "lead", Role: "team_leader"}}
	project := newProjectTestHandler(t, store, team, teamWithRoster("other"))
	if err := project.client.Create(context.Background(), humanCR("luo", "@luo:test")); err != nil {
		t.Fatal(err)
	}
	if err := project.client.Create(context.Background(), &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "lead", Namespace: "default"},
	}); err != nil {
		t.Fatal(err)
	}
	putTask(store, "teams/alpha/shared/tasks/main/meta.json", taskMeta(map[string]any{
		"task_id": "main", "task_kind": "main", "room_id": "!task:test",
	}))
	putTask(store, "teams/other/shared/tasks/foreign/meta.json", taskMeta(map[string]any{
		"task_id": "foreign", "task_kind": "main", "room_id": "!foreign:test",
	}))
	handler := NewTaskRecoveryHandler(project, ServerDeps{Client: project.client, Namespace: "default"})
	for _, test := range []struct {
		name, room, sender, taskID string
		worker                     bool
		eligible                   bool
		status                     int
	}{
		{"team", "!alpha:test", "@luo:test", "", false, true, 200},
		{"task", "!task:test", "@luo:test", "main", false, true, 200},
		{"foreign room", "!foreign:test", "@luo:test", "", false, false, 200},
		{"agent", "!alpha:test", "@bot:test", "", false, false, 200},
		{"non-leader", "!alpha:test", "@luo:test", "", true, false, 403},
	} {
		t.Run(test.name, func(t *testing.T) {
			query := url.Values{"roomId": {test.room}, "sender": {test.sender}}
			caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead", Team: "alpha"}
			if test.worker {
				caller.Role = authpkg.RoleWorker
			}
			request := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/runtime/leader-room-input?"+query.Encode(), nil), caller)
			response := httptest.NewRecorder()
			handler.LeaderRoomInput(response, request)
			var result struct {
				Eligible bool   `json:"eligible"`
				TaskID   string `json:"taskId"`
			}
			if response.Code != test.status || json.Unmarshal(response.Body.Bytes(), &result) != nil ||
				result.Eligible != test.eligible || result.TaskID != test.taskID {
				t.Fatalf("got %d %s", response.Code, response.Body.String())
			}
		})
	}
}
