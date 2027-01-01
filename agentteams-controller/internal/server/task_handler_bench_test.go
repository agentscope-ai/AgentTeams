package server

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// BenchmarkListTasks measures the task list scan over a populated store
// (T-63 performance coverage).
func BenchmarkListTasks(b *testing.B) {
	// Build the fixture with a throwaway T (coordinationFixture requires *testing.T).
	t := &testing.T{}
	coordination, store := coordinationFixture(t)
	h := NewTaskHandler(coordination.deps.Client, "default", store)
	// Seed 100 project/task meta documents under the alpha team prefix.
	for i := 0; i < 100; i++ {
		proj := fmt.Sprintf("teams/alpha/shared/projects/p%03d/meta.json", i)
		data := fmt.Sprintf(`{"project_id":"p%03d","team_id":"alpha","status":"active","tasks":[{"task_id":"p%03dt1","status":"assigned"}]}`, i, i)
		_ = store.PutObject(context.Background(), proj, []byte(data))
	}
	_ = ossfake.NewMemory
	req := httptest.NewRequest("GET", "/api/v1/tasks?team=alpha", nil)
	ctx := context.WithValue(req.Context(), authpkg.CallerKeyForTest(), &authpkg.CallerIdentity{
		Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha",
	})
	req = req.WithContext(ctx)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		h.ListTasks(rec, req)
		if rec.Code != 200 {
			b.Fatalf("ListTasks status = %d", rec.Code)
		}
	}
}
