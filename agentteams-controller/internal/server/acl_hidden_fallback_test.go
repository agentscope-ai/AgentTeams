package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// TestACLHiddenNoLegacyFallback pins the ACL cutover contract: a service
// 404 carrying X-Atf-ACL-Hidden (mapped to taskforge.ErrACLHidden) is a
// hidden existing project/task, never "not yet imported". The controller
// must answer hidden 404 and must not fall back to legacy storage.
func TestACLHiddenNoLegacyFallback(t *testing.T) {
	t.Run("project meta", func(t *testing.T) {
		store, _ := u43PutLegacyProjectMeta(t)
		r := &stubTaskForgeReader{projectErr: taskforge.ErrACLHidden}
		h := newProjectTestHandler(t, store, team("alpha-team"))
		h.SetTaskForgeReader(r, "agentteams-service")
		rec := httptest.NewRecorder()
		h.GetProjectMeta(rec, u43MetaReq("pm1"))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Workflow-Source"); got != "" {
			t.Fatalf("legacy fallback source = %q, want unset", got)
		}
		if got := rec.Header().Get("X-Atf-ACL-Hidden"); got != "" {
			t.Fatalf("internal marker leaked to the public response: %q", got)
		}
	})

	t.Run("task meta", func(t *testing.T) {
		store := ossfake.NewMemory()
		if err := store.PutObject(context.Background(), "teams/alpha-team/shared/tasks/t1/meta.json", []byte(`{"task_id":"t1"}`)); err != nil {
			t.Fatal(err)
		}
		r := &stubTaskForgeReader{taskErr: taskforge.ErrACLHidden}
		h := newProjectTestHandler(t, store, team("alpha-team"))
		h.SetTaskForgeReader(r, "agentteams-service")
		rec := httptest.NewRecorder()
		h.GetTaskMeta(rec, u43TaskMetaReq("t1"))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Workflow-Source"); got != "" {
			t.Fatalf("legacy fallback source = %q, want unset", got)
		}
	})

	t.Run("project rooms", func(t *testing.T) {
		store := seedProjectRoomsStore(t)
		r := &stubTaskForgeReader{roomsErr: taskforge.ErrACLHidden}
		h := newProjectTestHandler(t, store, team("alpha-team"))
		h.SetTaskForgeReader(r, "agentteams-service")
		rec := httptest.NewRecorder()
		h.GetProjectRooms(rec, d1RoomsReq("p1"))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Workflow-Source"); got != "" {
			t.Fatalf("legacy fallback source = %q, want unset", got)
		}
	})

	t.Run("project workflow", func(t *testing.T) {
		store := ossfake.NewMemory()
		putProject(store, "teams/alpha-team/shared/projects/w1/meta.json", map[string]any{
			"project_id": "w1", "title": "Legacy", "status": "active", "team_id": "alpha-team",
		})
		r := &stubTaskForgeReader{projectErr: taskforge.ErrACLHidden}
		h := newProjectTestHandler(t, store, team("alpha-team"))
		h.SetTaskForgeReader(r, "agentteams-service")
		rec := httptest.NewRecorder()
		h.GetProjectWorkflow(rec, d1WfReq("w1"))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Workflow-Source"); got != "" {
			t.Fatalf("legacy fallback source = %q, want unset", got)
		}
	})

	t.Run("project events", func(t *testing.T) {
		store := ossfake.NewMemory()
		putEventsProject(t, store)
		r := &stubTaskForgeReader{eventsErr: taskforge.ErrACLHidden}
		h := newProjectTestHandler(t, store)
		h.SetTaskForgeReader(r, "agentteams-service")
		rec := doGetProjectEvents(t, h, "/api/v1/projects/p1/events")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Workflow-Source"); got != "" {
			t.Fatalf("legacy fallback source = %q, want unset", got)
		}
	})

	t.Run("project history", func(t *testing.T) {
		store := seedProjectRoomsStore(t)
		r := &stubTaskForgeReader{historyErr: taskforge.ErrACLHidden}
		h := newProjectTestHandler(t, store, team("alpha-team"))
		h.SetTaskForgeReader(r, "agentteams-service")
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/history", nil)
		req.SetPathValue("id", "p1")
		req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
		rec := httptest.NewRecorder()
		h.GetProjectHistory(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
		}
	})
}
