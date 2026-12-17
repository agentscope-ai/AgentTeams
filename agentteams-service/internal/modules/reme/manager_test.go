package reme

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

// The running cap is enforced at Activate (design doc 10 §6): with
// REME_MAX_AGENTS ready processes, another activation fails closed.
func TestActivateFailsClosedAtCapacity(t *testing.T) {
	rows := []*AgentConfig{
		{AgentID: "agent-a", Status: StatusRunning, Version: 1},
		{AgentID: "agent-b", Status: StatusProvisioned, Version: 1},
	}
	m := NewManager(newFakeStore(rows...), Config{MaxAgents: 1}, nil)
	// A ready process: Activate only counts "running" with a live cmd.
	m.procs["agent-a"] = &proc{cfg: rows[0], state: "running", cmd: &exec.Cmd{Process: &os.Process{Pid: 1}}}
	if err := m.Activate(context.Background(), "agent-b"); !errors.Is(err, ErrAtCapacity) {
		t.Fatalf("Activate at capacity = %v, want ErrAtCapacity", err)
	}
}

// Activation locks are per agent: holding one agent's lock must not block a
// different agent's Activate (the old manager-wide mutex did).
func TestActivateLocksArePerAgent(t *testing.T) {
	rows := []*AgentConfig{
		{AgentID: "agent-a", Status: StatusProvisioned, Version: 1},
		{AgentID: "agent-b", Status: StatusProvisioned, Version: 1},
	}
	m := NewManager(newFakeStore(rows...), Config{MaxAgents: 8}, nil)
	m.activateLock("agent-a").Lock()
	defer m.activateLock("agent-a").Unlock()

	done := make(chan error, 1)
	go func() { done <- m.Activate(context.Background(), "agent-b") }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Activate without a configured VenvBin must fail")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Activate(agent-b) blocked on agent-a's activation lock")
	}
}
