package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// TestACLHiddenNoLegacyFallback pins the ACL cutover contract: a service
// 404 carrying X-Atf-ACL-Hidden (mapped to taskforge.ErrACLHidden) is a
// hidden existing task, never "not yet imported". TaskHandler must answer
// hidden 404 and must not fall back to legacy storage.
//
// The project read paths covered here before the ProjectHandler retirement
// (project meta, project rooms, project workflow, project events, project
// history) are gone with the controller; the task meta read below is the
// surviving TaskHandler surface.
func TestACLHiddenNoLegacyFallback(t *testing.T) {
	t.Run("task meta", func(t *testing.T) {
		store := ossfake.NewMemory()
		if err := store.PutObject(context.Background(), "teams/alpha-team/shared/tasks/t1/meta.json", []byte(`{"task_id":"t1"}`)); err != nil {
			t.Fatal(err)
		}
		r := &stubTaskForgeReader{taskErr: taskforge.ErrACLHidden}
		h := newTaskTestHandler(t, store, team("alpha-team"))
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
}
