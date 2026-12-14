package task

import (
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/contracts"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/notify"
)

// TestUpstreamTransitionContract keeps the live state machine identical to the
// upstream task-transitions.json contract (byte-copied into contracts/data).
func TestUpstreamTransitionContract(t *testing.T) {
	c, err := contracts.LoadTaskTransitions()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.States) != len(allStates) {
		t.Fatalf("states = %v, want %v", c.States, allStates)
	}
	for i, s := range allStates {
		if c.States[i] != string(s) {
			t.Fatalf("state[%d] = %s, want %s", i, c.States[i], s)
		}
	}
	contractTerminal := map[string]bool{}
	for _, s := range c.Terminal {
		contractTerminal[s] = true
	}
	for _, s := range allStates {
		if contractTerminal[string(s)] != IsTerminal(s) {
			t.Fatalf("terminal(%s) = %v, contract %v", s, IsTerminal(s), contractTerminal[string(s)])
		}
	}
	// Compare the live transition PAIRS with the contract's allowed pairs
	// (the canonical contract names states, not action names).
	type pair struct{ from, to string }
	want := map[pair]bool{}
	for from, tos := range c.Transitions {
		for _, to := range tos {
			want[pair{from, to}] = true
		}
	}
	got := map[pair]bool{}
	for from, acts := range transitions {
		for _, to := range acts {
			got[pair{string(from), string(to)}] = true
		}
	}
	for p := range want {
		if !got[p] {
			t.Fatalf("contract transition %s->%s missing from live table", p.from, p.to)
		}
	}
	for p := range got {
		if !want[p] {
			t.Fatalf("live transition %s->%s not allowed by contract", p.from, p.to)
		}
	}
}

func TestUpstreamSignalContract(t *testing.T) {
	m, err := contracts.LoadSignalMapping()
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]bool{}
	sources := map[string]bool{}
	for _, e := range m.Events {
		types[e.EventType] = true
		for _, s := range e.SourceEvents {
			sources[s] = true
		}
	}
	if len(m.Events) != 14 {
		t.Fatalf("contract events = %d, want 14", len(m.Events))
	}
	cat := notify.Catalog()
	if len(cat) != 14 {
		t.Fatalf("catalog = %d, want 14", len(cat))
	}
	for _, s := range cat {
		if !types[s.Type] {
			t.Fatalf("catalog type %s not in upstream contract", s.Type)
		}
		if !sources[s.SourceEvent] {
			t.Fatalf("catalog source_event %s not in upstream contract", s.SourceEvent)
		}
	}
	for _, kind := range []string{"task.submit", "task.accept", "task.cancel", "task.block", "task.unblocked", "task.approval_requested"} {
		if _, ok := notify.MapEvent(kind); !ok {
			t.Fatalf("event kind %s not mapped", kind)
		}
	}
}
