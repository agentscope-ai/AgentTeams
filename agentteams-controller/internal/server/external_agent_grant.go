package server

import (
	"context"
	"sort"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// externalAgentReader returns the EA persistence backend configured for this
// server: the shared service-backed store when
// AGENTTEAMS_EXTERNAL_AGENT_BACKEND=service, otherwise the CR-backed lookup.
// The CR lookup prefers the uncached API reader when available so a
// just-created binding/assignment is visible in the same request chain.
func externalAgentReader(deps ServerDeps) authpkg.ExternalAgentLookup {
	if deps.ExternalAgentBackend != nil {
		return deps.ExternalAgentBackend
	}
	reader := deps.APIReader
	if reader == nil {
		reader = deps.Client
	}
	return authpkg.NewCRExternalAgentLookup(reader, deps.Namespace)
}

// externalAgentByRef resolves an ExternalAgent by CR name, Matrix user id or
// Matrix localpart. Workers and external agents share one assignee identity
// namespace; callers use this only after the target is known not to be a
// Worker CR.
func externalAgentByRef(ctx context.Context, lookup authpkg.ExternalAgentLookup, ref string) (*v1beta1.ExternalAgent, error) {
	ref = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ref), "user:"))
	if ref == "" || lookup == nil {
		return nil, nil
	}
	items, err := lookup.ListExternalAgents(ctx)
	if err != nil {
		return nil, err
	}
	localpart := ref
	if strings.HasPrefix(ref, "@") {
		if idx := strings.Index(localpart, ":"); idx > 0 {
			localpart = localpart[1:idx]
		}
	}
	var found *v1beta1.ExternalAgent
	for i := range items {
		a := &items[i]
		match := ref == a.Name || ref == a.Status.MatrixUserID ||
			(strings.HasPrefix(ref, "@") && ref == a.Status.MatrixUserID) ||
			(strings.HasPrefix(ref, "@") && localpart != "" && localpart == a.Spec.MatrixHandle) ||
			(strings.HasPrefix(ref, "@") && localpart != "" && localpart == a.Name)
		if !match {
			continue
		}
		if found != nil && found.Name != a.Name {
			return nil, errCoordinationRejected
		}
		found = a
	}
	return found, nil
}

// externalAgentBound reports whether the agent currently has a live binding
// (not revoked/unbound/expired/deleting). Assignment/execution eligibility
// requires this; display/roster may still show an unbound owner-team agent.
func externalAgentBound(agent *v1beta1.ExternalAgent, now time.Time) bool {
	if agent == nil || !agent.DeletionTimestamp.IsZero() {
		return false
	}
	if agent.Status.Status != v1beta1.ExternalAgentStatusBound || agent.Status.BindingTokenHash == "" {
		return false
	}
	if agent.Status.BindingExpiresAt == "" {
		return true
	}
	expires, err := time.Parse(time.RFC3339, agent.Status.BindingExpiresAt)
	if err != nil {
		return false
	}
	return now.Before(expires)
}

// teamHasExternalAgent reports whether teamName is in the agent's effective
// owner-derived (and optionally delegated) team scope.
func teamHasExternalAgent(ctx context.Context, lookup authpkg.ExternalAgentLookup, agent *v1beta1.ExternalAgent, teamName string) (bool, error) {
	if agent == nil || strings.TrimSpace(teamName) == "" {
		return false, nil
	}
	teams, err := lookup.ExternalAgentTeamScope(ctx, agent)
	if err != nil {
		return false, err
	}
	for _, team := range teams {
		if team == teamName {
			return true, nil
		}
	}
	return false, nil
}

// externalAgentAssignableBy enforces the role-specific assignment authority.
// For an assistant (the owner's secretary) only the owner Human H (direct
// assignment) or a Team Leader of a team H currently belongs to (within the
// delegated scope) may assign or instruct it. A worker is assigned by the
// Leader of its own Team under the normal team rules; ownerHuman never grants
// assignment authority over a worker. External agents themselves, unrelated
// humans/leaders and other admins are denied. The agent must be bound and the
// target team must be in its effective team scope.
func externalAgentAssignableBy(ctx context.Context, lookup authpkg.ExternalAgentLookup, caller *authpkg.CallerIdentity, team string, agent *v1beta1.ExternalAgent) bool {
	if caller == nil || agent == nil || caller.Role == authpkg.RoleExternalAgent {
		return false
	}
	if !externalAgentBound(agent, time.Now()) {
		return false
	}
	effective, err := lookup.ExternalAgentTeamScope(ctx, agent)
	if err != nil {
		return false
	}
	teamAllowed := func(name string) bool {
		name = strings.TrimSpace(name)
		if name == "" {
			return false
		}
		for _, t := range effective {
			if t == name {
				return true
			}
		}
		return false
	}
	if agent.Spec.EffectiveRole() == v1beta1.ExternalAgentRoleWorker {
		// A worker follows the team's normal assignment rules: only the
		// Leader of the worker's own Team may assign it.
		if caller.Role != authpkg.RoleTeamLeader {
			return false
		}
		leaderTeam := strings.TrimSpace(caller.Team)
		if leaderTeam == "" {
			return false
		}
		if strings.TrimSpace(team) != "" && strings.TrimSpace(team) != leaderTeam {
			return false
		}
		return teamAllowed(leaderTeam)
	}
	owner := strings.TrimSpace(agent.Spec.OwnerHuman)
	if owner == "" {
		return false
	}
	// The owner Human's direct assignment. L1 owners authenticate as admin
	// (Username is the Human CR name); L2 owners authenticate as human.
	if (caller.Role == authpkg.RoleHuman || caller.Role == authpkg.RoleAdmin) && caller.Username == owner {
		if strings.TrimSpace(team) == "" {
			return true
		}
		return teamAllowed(team)
	}
	// A Leader of one of the owner's teams (delegated scope), only for that
	// leader's own team.
	if caller.Role == authpkg.RoleTeamLeader {
		leaderTeam := strings.TrimSpace(caller.Team)
		if leaderTeam == "" {
			return false
		}
		if strings.TrimSpace(team) != "" && strings.TrimSpace(team) != leaderTeam {
			return false
		}
		return teamAllowed(leaderTeam)
	}
	return false
}

// externalAgentsForTeam returns every ExternalAgent whose effective team
// scope contains this team: assistants whose owner Human currently belongs
// to it (intersected with delegatedTeams; the Team roster is optional for
// them), plus workers whose authoritative spec.team is this Team and whose
// roster entry is valid. Team.spec.externalAgentMembers is authoritative for
// workers and optional/display-only for assistants.
func externalAgentsForTeam(ctx context.Context, lookup authpkg.ExternalAgentLookup, teamName string) ([]v1beta1.ExternalAgent, error) {
	if lookup == nil || strings.TrimSpace(teamName) == "" {
		return nil, nil
	}
	items, err := lookup.ListExternalAgents(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]v1beta1.ExternalAgent, 0)
	for i := range items {
		agent := &items[i]
		teams, err := lookup.ExternalAgentTeamScope(ctx, agent)
		if err != nil {
			continue // fail closed: missing/invalid owner means no team scope
		}
		for _, t := range teams {
			if t == teamName {
				out = append(out, *agent)
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// stripExternalAgentMemberRole normalizes a Team.externalAgentMembers role
// for display; the CR voice slot wins when the optional ref role is empty.
func effectiveExternalMemberRole(agent *v1beta1.ExternalAgent, refRole string) string {
	if strings.TrimSpace(refRole) == v1beta1.ExternalAgentRoleAssistant {
		return v1beta1.ExternalAgentRoleAssistant
	}
	if strings.TrimSpace(refRole) == v1beta1.ExternalAgentRoleWorker {
		return v1beta1.ExternalAgentRoleWorker
	}
	if agent != nil {
		return agent.Spec.EffectiveRole()
	}
	return v1beta1.ExternalAgentRoleWorker
}
