// Package task is the task module domain layer. This file holds the pure
// 9-state machine: the transition table is the live TeamHarness contract
// (plugins/teamharness/contracts/task-transitions.json) plus the restore
// action that 1.2.8 adds behind an approval.
package task

import "fmt"

// State is one of the nine task states.
type State string

const (
	StatePlanned    State = "planned"
	StatePrepared   State = "prepared"
	StateAssigned   State = "assigned"
	StateInProgress State = "in_progress"
	StateSubmitted  State = "submitted"
	StateCompleted  State = "completed"
	StateRevision   State = "revision"
	StateBlocked    State = "blocked"
	StateCancelled  State = "cancelled"
)

// Action is a named task transition request.
type Action string

const (
	ActionPrepare Action = "prepare"
	ActionAssign  Action = "assign"
	ActionStart   Action = "start"
	ActionSubmit  Action = "submit"
	ActionAccept  Action = "accept"
	ActionReject  Action = "reject"
	ActionBlock   Action = "block"
	ActionCancel  Action = "cancel"
	ActionRestore Action = "restore"
	// ActionComplete is the S4 (D5) main-task completion edge
	// in_progress -> completed with the final report + artifacts. Like
	// restore it is deliberately NOT in the contract transition table
	// (TestContractFileSync pins the table to
	// plugins/teamharness/contracts/task-transitions.json): Apply always
	// rejects it and the store Transition path validates it instead.
	ActionComplete Action = "complete"
	// ActionReopen is the 1.2.8 terminal-reopen event action. It is NOT a
	// contract transition: Apply always rejects it; only the reopen store
	// path (B13-1) uses it as the audit/event action label.
	ActionReopen Action = "reopen"
)

var allStates = []State{
	StatePlanned, StatePrepared, StateAssigned, StateInProgress, StateSubmitted,
	StateCompleted, StateRevision, StateBlocked, StateCancelled,
}

var allActions = []Action{
	ActionPrepare, ActionAssign, ActionStart, ActionSubmit, ActionAccept,
	ActionReject, ActionBlock, ActionCancel, ActionRestore, ActionComplete,
}

var terminal = map[State]bool{
	StateCompleted: true,
	StateRevision:  true,
	StateBlocked:   true,
	StateCancelled: true,
}

// transitions is the live contract: only the five active states have
// outgoing edges, and blocked is reachable only from submitted.
var transitions = map[State]map[Action]State{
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

// ErrUnknownState marks a state value outside the nine states.
var ErrUnknownState = fmt.Errorf("task: unknown state")

// ErrUnknownAction marks an action value outside the known actions.
var ErrUnknownAction = fmt.Errorf("task: unknown action")

// ErrApprovalRequired marks a restore without an approved approval record.
var ErrApprovalRequired = fmt.Errorf("task: restore requires an approved approval")

// ErrApprovalRejected marks a restore retried with a rejected/expired approval.
var ErrApprovalRejected = fmt.Errorf("task: approval was rejected or expired; request a new approval")

// ErrApprovalExpired marks a decision on an expired pending approval.
var ErrApprovalExpired = fmt.Errorf("task: approval has expired")

// ErrArtifactInvalid marks a malformed artifact registration.
var ErrArtifactInvalid = fmt.Errorf("task: invalid artifact")

// ErrDependencyNotSatisfied marks an accept whose dependencies are unfinished.
var ErrDependencyNotSatisfied = fmt.Errorf("task: dependency not satisfied")

// TransitionError reports a rejected transition and is safe to return to a
// client after mapping to the HTTP 409 envelope.
type TransitionError struct {
	From   State
	Action Action
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("task: cannot %s from %s", e.Action, e.From)
}

// ValidState reports whether s is one of the nine states.
func ValidState(s State) bool {
	for _, v := range allStates {
		if v == s {
			return true
		}
	}
	return false
}

// ValidAction reports whether a is one of the known actions.
func ValidAction(a Action) bool {
	for _, v := range allActions {
		if v == a {
			return true
		}
	}
	return false
}

// IsTerminal reports whether the state has no normal outgoing edge. Restore
// is the only way out of a terminal state.
func IsTerminal(s State) bool { return terminal[s] }

// Apply validates a normal transition and returns the next state.
func Apply(from State, action Action) (State, error) {
	if !ValidState(from) {
		return "", fmt.Errorf("%w: %q", ErrUnknownState, from)
	}
	if !ValidAction(action) {
		return "", fmt.Errorf("%w: %q", ErrUnknownAction, action)
	}
	if action == ActionRestore {
		return "", &TransitionError{From: from, Action: action}
	}
	if action == ActionComplete {
		// S4 (D5): complete is validated in the store Transition path
		// (in_progress -> completed with a final report), not in the
		// contract table.
		return "", &TransitionError{From: from, Action: action}
	}
	next, ok := transitions[from][action]
	if !ok {
		return "", &TransitionError{From: from, Action: action}
	}
	return next, nil
}

// CanApply reports whether the action would be accepted from the state.
func CanApply(from State, action Action) bool {
	_, err := Apply(from, action)
	return err == nil
}

// Targets returns the allowed target states from s (used by the contract
// synchronization test).
func Targets(s State) []State {
	set := map[State]bool{}
	for _, next := range transitions[s] {
		set[next] = true
	}
	out := make([]State, 0, len(set))
	for v := range allStates {
		if set[allStates[v]] {
			out = append(out, allStates[v])
		}
	}
	return out
}

// Restore returns the state a restore targets (planned) when the source is
// terminal and the approval is granted.
func Restore(from State, approved bool) (State, error) {
	if !ValidState(from) {
		return "", fmt.Errorf("%w: %q", ErrUnknownState, from)
	}
	if !IsTerminal(from) {
		return "", &TransitionError{From: from, Action: ActionRestore}
	}
	if !approved {
		return "", ErrApprovalRequired
	}
	return StatePlanned, nil
}

// ContractStates returns the states in contract order (for tooling and the
// synchronization test).
func ContractStates() []State { return append([]State(nil), allStates...) }

// ContractActions returns the actions in declaration order.
func ContractActions() []Action { return append([]Action(nil), allActions...) }
