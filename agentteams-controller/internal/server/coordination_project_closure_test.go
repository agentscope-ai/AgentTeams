package server

import (
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func TestProjectRoomID(t *testing.T) {
	rooms := []struct {
		RoomID string `json:"room_id"`
		Kind   string `json:"kind"`
	}{
		{RoomID: "!task:local", Kind: "task"},
		{RoomID: "!project:local", Kind: "project"},
	}
	if got := projectRoomID(rooms); got != "!project:local" {
		t.Fatalf("projectRoomID = %q", got)
	}
	if got := projectRoomID(nil); got != "" {
		t.Fatalf("empty projectRoomID = %q", got)
	}
}

func TestExplicitProjectMainOnlyReady(t *testing.T) {
	p := map[string]any{
		"task_kind": "main",
		"status":    "in_progress",
		"tasks": []any{
			map[string]any{"task_id": "main-1", "status": "completed"},
		},
	}
	if !coordinationReady(p) {
		t.Fatal("main-only completed task should be ready")
	}
	p["tasks"] = []any{map[string]any{"task_id": "main-1", "status": "in_progress"}}
	if coordinationReady(p) {
		t.Fatal("in-progress main-only task must not be ready")
	}
}

func TestCallerDisplayNameFallsBackToWorker(t *testing.T) {
	if got := callerDisplayName(&authpkg.CallerIdentity{WorkerName: "deepworker"}); got != "deepworker" {
		t.Fatalf("worker fallback = %q", got)
	}
	if got := callerDisplayName(&authpkg.CallerIdentity{Username: "alice", WorkerName: "w"}); got != "alice" {
		t.Fatalf("username = %q", got)
	}
	if got := callerDisplayName(nil); got != "" {
		t.Fatalf("nil = %q", got)
	}
}

func TestProjectClosureGateDefaultOff(t *testing.T) {
	t.Setenv("AGENTTEAMS_PROJECT_CLOSURE", "")
	if projectClosureEnabled() {
		t.Fatal("project closure must default off")
	}
	t.Setenv("AGENTTEAMS_PROJECT_CLOSURE", "1")
	if !projectClosureEnabled() {
		t.Fatal("project closure env opt-in did not enable the gate")
	}
}
