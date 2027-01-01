package server

import (
	"context"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// BenchmarkResolveTaskAssigned measures the coordination resolve hot path
// for a task_assigned event (T-63 performance coverage).
func BenchmarkResolveTaskAssigned(b *testing.B) {
	h, _ := coordinationFixture(&testing.T{})
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	evt := coordinationEvent{MainTaskID: "p1", Kind: "task_assigned", TaskID: "t1", DeliveryID: "delegate-1"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := h.resolve(context.Background(), evt, caller); err != nil {
			b.Fatalf("resolve: %v", err)
		}
	}
}
