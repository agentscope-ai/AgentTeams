package task

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

var want = map[State]map[Action]State{
	StatePlanned: {
		ActionPrepare: StatePrepared,
		ActionAssign:  StateAssigned,
		ActionStart:   StateInProgress,
		ActionSubmit:  StateSubmitted,
		ActionCancel:  StateCancelled,
	},
	StatePrepared: {
		ActionAssign: StateAssigned,
		ActionCancel: StateCancelled,
	},
	StateAssigned: {
		ActionStart:  StateInProgress,
		ActionSubmit: StateSubmitted,
		ActionCancel: StateCancelled,
	},
	StateInProgress: {
		ActionSubmit: StateSubmitted,
		ActionCancel: StateCancelled,
	},
	StateSubmitted: {
		ActionAccept: StateCompleted,
		ActionReject: StateRevision,
		ActionBlock:  StateBlocked,
		ActionCancel: StateCancelled,
	},
}

func TestApplyMatrix(t *testing.T) {
	for _, from := range ContractStates() {
		for _, action := range ContractActions() {
			wantNext, ok := want[from][action]
			got, err := Apply(from, action)
			if ok {
				if err != nil || got != wantNext {
					t.Fatalf("Apply(%s, %s) = %q, %v; want %q", from, action, got, err, wantNext)
				}
				continue
			}
			if err == nil {
				t.Fatalf("Apply(%s, %s) = %q; want error", from, action, got)
			}
		}
	}
}

func TestTerminalStates(t *testing.T) {
	for _, s := range []State{StateCompleted, StateRevision, StateBlocked, StateCancelled} {
		if !IsTerminal(s) {
			t.Fatalf("%s should be terminal", s)
		}
		for _, a := range ContractActions() {
			if _, err := Apply(s, a); err == nil {
				t.Fatalf("Apply(%s, %s) should fail", s, a)
			}
		}
	}
	for _, s := range []State{StatePlanned, StatePrepared, StateAssigned, StateInProgress, StateSubmitted} {
		if IsTerminal(s) {
			t.Fatalf("%s should not be terminal", s)
		}
	}
}

func TestUnknownStateAndAction(t *testing.T) {
	if _, err := Apply("nope", ActionSubmit); !errors.Is(err, ErrUnknownState) {
		t.Fatalf("unknown state error = %v", err)
	}
	if _, err := Apply(StatePlanned, "nope"); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("unknown action error = %v", err)
	}
}

func TestRestore(t *testing.T) {
	for _, s := range []State{StateCompleted, StateRevision, StateBlocked, StateCancelled} {
		if next, err := Restore(s, true); err != nil || next != StatePlanned {
			t.Fatalf("Restore(%s, approved) = %q, %v", s, next, err)
		}
		if _, err := Restore(s, false); !errors.Is(err, ErrApprovalRequired) {
			t.Fatalf("Restore(%s, unapproved) error = %v", s, err)
		}
	}
	for _, s := range []State{StatePlanned, StatePrepared, StateAssigned, StateInProgress, StateSubmitted} {
		if _, err := Restore(s, true); err == nil {
			t.Fatalf("Restore(%s) should fail", s)
		}
	}
}

type contract struct {
	States      []State           `json:"states"`
	Terminal    []State           `json:"terminal"`
	Transitions map[State][]State `json:"transitions"`
}

func TestContractFileSync(t *testing.T) {
	path := filepath.Join("..", "..", "..", "..", "plugins", "teamharness", "contracts", "task-transitions.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("contract file not available: %v", err)
	}
	var c contract
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse contract: %v", err)
	}
	got := ContractStates()
	if len(got) != len(c.States) {
		t.Fatalf("states = %v, contract = %v", got, c.States)
	}
	for i := range got {
		if got[i] != c.States[i] {
			t.Fatalf("states[%d] = %q, contract = %q", i, got[i], c.States[i])
		}
	}
	for _, s := range got {
		if IsTerminal(s) != containsState(c.Terminal, s) {
			t.Fatalf("terminal(%s) mismatch", s)
		}
	}
	for _, from := range got {
		wantTargets := c.Transitions[from]
		gotTargets := Targets(from)
		if len(gotTargets) != len(wantTargets) {
			t.Fatalf("Targets(%s) = %v, contract = %v", from, gotTargets, wantTargets)
		}
		for _, w := range wantTargets {
			if !containsState(gotTargets, w) {
				t.Fatalf("Targets(%s) = %v missing %q", from, gotTargets, w)
			}
		}
	}
}

func containsState(list []State, s State) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
