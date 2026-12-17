package auth

import (
	"context"
	"fmt"
	"sort"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// HumanAccessibleTeams resolves the team set a Human CR controls. It mirrors
// the Matrix authenticator's L2 scope: explicit accessibleTeams plus teams
// where the human is the admin or an explicit human member. L1 (admin)
// resolves to every Team in the namespace; L3 cannot own an assistant.
func HumanAccessibleTeams(ctx context.Context, c client.Reader, namespace string, human *v1beta1.Human) ([]string, error) {
	if human == nil {
		return nil, fmt.Errorf("human is required")
	}
	if !human.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("human %q is being deleted", human.Name)
	}
	var teamList v1beta1.TeamList
	if err := c.List(ctx, &teamList, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list teams for human %q: %w", human.Name, err)
	}
	seen := make(map[string]struct{})
	out := make([]string, 0)
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	switch human.Spec.PermissionLevel {
	case 1:
		for i := range teamList.Items {
			add(teamList.Items[i].Name)
		}
	case 2:
		for _, name := range human.Spec.AccessibleTeams {
			add(name)
		}
		for i := range teamList.Items {
			team := &teamList.Items[i]
			member := team.Spec.Admin != nil && team.Spec.Admin.Name == human.Name
			for _, hm := range team.Spec.HumanMembers {
				if hm.MatrixUserID != "" && human.Status.MatrixUserID != "" {
					member = member || hm.MatrixUserID == human.Status.MatrixUserID
				} else if hm.Name != "" {
					member = member || hm.Name == human.Name
				}
			}
			if member {
				add(team.Name)
			}
		}
	default:
		return nil, fmt.Errorf("human %q has unsupported permissionLevel %d for delegation (1=admin, 2=team)", human.Name, human.Spec.PermissionLevel)
	}
	sort.Strings(out)
	return out, nil
}

// TeamHasHuman reports whether a Team has at least one human anchor: an
// admin or a human member. An external worker may only belong to a team
// that links back to a person (team -> human).
func TeamHasHuman(team *v1beta1.Team) bool {
	if team == nil {
		return false
	}
	return team.Spec.Admin != nil || len(team.Spec.HumanMembers) > 0
}

// TeamHasExternalAgent reports whether the Team's externalAgentMembers roster
// lists name.
func TeamHasExternalAgent(team *v1beta1.Team, name string) bool {
	if team == nil || name == "" {
		return false
	}
	for _, ref := range team.Spec.ExternalAgentMembers {
		if ref.Name == name {
			return true
		}
	}
	return false
}

// ExternalAgentTeamScope resolves the authoritative team scope of an
// ExternalAgent from live state:
//   - assistant (the owner's secretary): the owner Human's current accessible
//     teams intersected with spec.delegatedTeams (empty delegates all owner
//     teams); spec.team is only a legacy hint;
//   - worker: its spec.team, provided the Team exists, still lists the worker
//     in spec.externalAgentMembers (the authoritative worker roster) and has
//     a human anchor (admin or humanMembers). ownerHuman never contributes
//     to a worker's scope.
//
// It is the single authority source for assignment eligibility, room
// invites and TaskForge claims. A deleted/revoked/unbound agent's scope is
// still resolved (the caller decides whether execution eligibility requires
// bound state), but invalid bindings fail closed.
func ExternalAgentTeamScope(ctx context.Context, c client.Reader, namespace string, agent *v1beta1.ExternalAgent) ([]string, error) {
	if agent == nil {
		return nil, fmt.Errorf("external agent is required")
	}
	if !agent.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("external agent %q is being deleted", agent.Name)
	}
	if agent.Spec.EffectiveRole() == v1beta1.ExternalAgentRoleWorker {
		teamName := strings.TrimSpace(agent.Spec.Team)
		if teamName == "" {
			return nil, fmt.Errorf("external worker %q has no team binding", agent.Name)
		}
		var team v1beta1.Team
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: teamName}, &team); err != nil {
			return nil, fmt.Errorf("get external worker team %q: %w", teamName, err)
		}
		if !team.DeletionTimestamp.IsZero() {
			return nil, fmt.Errorf("external worker team %q is being deleted", teamName)
		}
		if !TeamHasHuman(&team) {
			return nil, fmt.Errorf("external worker team %q has no human members", teamName)
		}
		if !TeamHasExternalAgent(&team, agent.Name) {
			return nil, fmt.Errorf("external worker %q is not in team %q externalAgentMembers roster", agent.Name, teamName)
		}
		return []string{teamName}, nil
	}
	ownerName := strings.TrimSpace(agent.Spec.OwnerHuman)
	if ownerName == "" {
		return nil, fmt.Errorf("external agent %q has no ownerHuman binding", agent.Name)
	}
	var owner v1beta1.Human
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ownerName}, &owner); err != nil {
		return nil, fmt.Errorf("get external agent owner human %q: %w", ownerName, err)
	}
	ownerTeams, err := HumanAccessibleTeams(ctx, c, namespace, &owner)
	if err != nil {
		return nil, err
	}
	return DelegatedTeamScope(ownerTeams, agent.Spec.DelegatedTeams), nil
}

// DelegatedTeamScope intersects the owner's current teams with the optional
// explicit delegation. Empty delegation inherits the owner's full set; an
// explicit list can only narrow it (never expand beyond the owner).
func DelegatedTeamScope(ownerTeams, delegated []string) []string {
	if len(delegated) == 0 {
		out := make([]string, len(ownerTeams))
		copy(out, ownerTeams)
		sort.Strings(out)
		return out
	}
	allowed := make(map[string]struct{}, len(ownerTeams))
	for _, team := range ownerTeams {
		allowed[team] = struct{}{}
	}
	seen := make(map[string]struct{}, len(delegated))
	out := make([]string, 0, len(delegated))
	for _, team := range delegated {
		team = strings.TrimSpace(team)
		if team == "" {
			continue
		}
		if _, ok := allowed[team]; !ok {
			continue
		}
		if _, ok := seen[team]; ok {
			continue
		}
		seen[team] = struct{}{}
		out = append(out, team)
	}
	sort.Strings(out)
	return out
}
