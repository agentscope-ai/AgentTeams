package task

import (
	"encoding/json"
	"strings"
)

// External worker-capable identities (RoleExternalAgent) are execution-only:
// they may claim/start, progress, block and submit their own assigned work,
// but never assign/reassign, approve/review, complete, cancel, restore or
// reopen. Approval/settlement surfaces remain human/Leader decisions.
//
// The controller enforces the same matrix at its HTTP boundary; these service
// checks are defense in depth for deployments where a caller reaches the
// task module directly through the signed claims surface.

// externalTaskActionAllowed reports whether an external actor may invoke a
// task transition action.
func externalTaskActionAllowed(action Action) bool {
	switch action {
	case ActionStart, ActionSubmit, ActionBlock:
		return true
	default:
		return false
	}
}

// externalActor reports whether an actor is an external worker identity.
func externalActor(a Actor) bool { return IsExternalActor(a.Type) }

// taskAssignedByLeader reports whether the plan-dispatch assignment intent on
// the execution task names actorID as the assigning Leader.
func taskAssignedByLeader(t *Task, actorID string) bool {
	if t == nil || actorID == "" || len(t.MetadataJSON) == 0 {
		return false
	}
	var meta struct {
		Notifications map[string]struct {
			ActorRole string `json:"actor_role"`
			ActorName string `json:"actor_name"`
		} `json:"task_notifications"`
	}
	if json.Unmarshal(t.MetadataJSON, &meta) != nil {
		return false
	}
	assigned, ok := meta.Notifications["assigned"]
	if !ok {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(assigned.ActorRole)) {
	case "leader", "team-leader", "team_leader":
	default:
		return false
	}
	return canonicalTaskAccount(assigned.ActorName) == canonicalTaskAccount(actorID)
}

// canonicalTaskAccount strips a Matrix domain and lowercases so an assignee
// written as @agent:server and an actor name "agent" compare equal.
func canonicalTaskAccount(v string) string {
	text := strings.TrimSpace(v)
	text = strings.TrimPrefix(text, "user:")
	if strings.HasPrefix(text, "@") {
		text = strings.TrimPrefix(text, "@")
		if idx := strings.Index(text, ":"); idx >= 0 {
			text = text[:idx]
		}
	}
	return strings.ToLower(strings.TrimSpace(text))
}

// externalCanExecuteTask enforces that an external worker may only
// start/submit/claim/progress tasks assigned to it (or tasks it created with
// no assignee). Any other task in the project — even readable via the owner's
// team grant — is off-limits for execution.
func externalCanExecuteTask(t *Task, a Actor) bool {
	if t == nil || !externalActor(a) {
		return true
	}
	if strings.TrimSpace(t.AssigneeID) != "" {
		return canonicalTaskAccount(t.AssigneeID) == canonicalTaskAccount(a.ID)
	}
	return t.CreatorType == a.Type && canonicalTaskAccount(t.CreatorID) == canonicalTaskAccount(a.ID)
}

// externalStatusLane mirrors the worker-only status lane: external workers
// may acknowledge/start work and submit a candidate, but never close,
// cancel, reopen or revise a task through a meta commit.
func externalStatusLane(from, to State) bool {
	if from == to {
		return true
	}
	switch to {
	case StateInProgress:
		return from == StatePlanned || from == StatePrepared || from == StateAssigned
	case StateSubmitted:
		return from == StateInProgress
	}
	return false
}

// externalAssigneeAcceptance enforces the acceptance/decision authority for
// tasks assigned to an external worker-capable identity:
//   - never self-approval: the assignee (or its on_behalf_of) can never
//     accept/reject/complete/restore its own task;
//   - a team task assigned by a Leader is accepted/rejected/closed only by
//     that Leader;
//   - a task the owner Human assigned directly (creator human) is
//     accepted/rejected/closed only by that owner Human;
//   - unknown provenance fails closed for external-assigned tasks.
//
// Non-external assignees keep the pre-existing project ACL behavior.
func externalAssigneeAcceptance(t *Task, action Action, a Actor) error {
	if t == nil || !strings.EqualFold(strings.TrimSpace(t.AssigneeType), "external") {
		return nil
	}
	switch action {
	case ActionAccept, ActionReject, ActionComplete:
	default:
		// Acceptance/decision authority only constrains review actions;
		// the assignee must still be able to start, submit and block its
		// own work.
		return nil
	}
	assignee := canonicalTaskAccount(t.AssigneeID)
	if assignee != "" && (canonicalTaskAccount(a.ID) == assignee || canonicalTaskAccount(a.OnBehalfOfID) == assignee) {
		return ErrForbidden
	}
	actorHuman := a.Type == "human" || (a.Type == "system" && a.Human)
	actorLeader := a.Type == "leader" || a.Type == "team-leader"
	// A leader assignment carries the assigning actor in the task
	// notification intent (controller plan dispatch writes it atomically
	// with the execution record).
	if actorLeader && taskAssignedByLeader(t, a.ID) {
		return nil
	}
	if len(t.MetadataJSON) > 0 {
		var meta struct {
			Notifications map[string]struct {
				ActorRole string `json:"actor_role"`
			} `json:"task_notifications"`
		}
		if json.Unmarshal(t.MetadataJSON, &meta) == nil {
			if assigned, ok := meta.Notifications["assigned"]; ok {
				role := strings.TrimSpace(assigned.ActorRole)
				if role == "team-leader" || role == "leader" {
					return ErrForbidden
				}
			}
		}
	}
	switch t.CreatorType {
	case "leader", "team-leader":
		if actorLeader && canonicalTaskAccount(a.ID) == canonicalTaskAccount(t.CreatorID) {
			return nil
		}
	case "human":
		if actorHuman && canonicalTaskAccount(a.ID) == canonicalTaskAccount(t.CreatorID) {
			return nil
		}
	case "system":
		// L1 Human owners authenticate as ActorSystem with the signed Human
		// attestation (Human=true) and keep their Human CR name as the actor
		// id. Only such a human-attested creator row counts as the owner;
		// system-materialized rows rely on the leader notification above and
		// otherwise fail closed.
		if a.Human && actorHuman && canonicalTaskAccount(a.ID) == canonicalTaskAccount(t.CreatorID) {
			return nil
		}
	}
	return ErrForbidden
}
