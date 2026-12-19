package knowledge

import "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"

// Policy is the knowledge ACL. It is deliberately a pure function over the
// resolved caller identity (Entry/api Human L1/L2, plus worker/leader) and a
// ScopeInfo, so the same predicate governs scopes, every read route and
// reindex, and it is testable without HTTP or a database.
//
// Rules (SCOPE-MODEL-KB-KG §"L1/L2 分权" + 1412-02 §6):
//
//   - L1  = RoleAdmin / RoleManager: every scope (audited read).
//   - L2  = RoleHuman (HumanPermissionLevel 2): own human scope only; the
//     team scopes in accessibleTeams; project scopes whose participating
//     teams intersect accessibleTeams or whose member list contains the
//     caller. NEVER another human's private scope and NEVER an agent scope.
//   - L3  = RoleHuman with AccessibleWorkers (worker-scoped, read only): the
//     explicitly assigned agent scopes only (no team/human/project).
//   - RoleTeamLeader: its team scope, projects that team participates in,
//     and the agent scopes owned by that team (operator read, 1412-02 §6).
//   - RoleWorker: its own agent scope only.
//   - reindex is maintenance (admin/ops): L1 only in v1.
//
// Unauthorized scopes answer 404 (not 403) so a caller cannot probe scope
// ids; the handler never leaks "exists but forbidden" (-style hiding).
type Policy struct{}

// CanRead reports whether caller may read the scope's tree/graph/content/
// search projections.
func (Policy) CanRead(caller *identity.Identity, info ScopeInfo) bool {
	if caller == nil {
		return false
	}
	switch caller.Role {
	case identity.RoleAdmin, identity.RoleManager:
		return true
	case identity.RoleHuman:
		if info.Kind == ScopeHuman {
			return isOwnHumanScope(caller, info)
		}
		if len(caller.AccessibleWorkers) > 0 {
			// L3: explicitly assigned worker-scoped read only.
			return info.Kind == ScopeAgent && containsString(caller.AccessibleWorkers, info.Owner)
		}
		switch info.Kind {
		case ScopeTeam, ScopeProject:
			return matchesCallerScope(caller, info)
		default:
			return false // agent private / other human: L2 never reads them
		}
	case identity.RoleTeamLeader:
		switch info.Kind {
		case ScopeTeam:
			return caller.TeamMatches(info.Owner) || containsString(info.Members, caller.Username)
		case ScopeProject:
			return intersectsTeams(caller, info.Teams) || containsString(info.Members, caller.Username)
		case ScopeAgent:
			return info.Team != "" && caller.TeamMatches(info.Team)
		default:
			return false
		}
	case identity.RoleWorker:
		return info.Kind == ScopeAgent && workerOwnsScope(caller, info)
	case identity.RoleExternalAgent:
		// Owner-bound external assistants read the owner's anchors online,
		// read-only (Phase 1): own human scope + the owner's team/project
		// scope membership. No agent scope, no writes, no reindex.
		if caller.OwnerHuman == "" {
			return false
		}
		owner := *caller
		owner.Role = identity.RoleHuman
		owner.Username = caller.OwnerHuman
		owner.MatrixUserID = ""
		owner.AccessibleWorkers = nil
		return Policy{}.CanRead(&owner, info)
	default:
		return false
	}
}

// CanReindex reports whether caller may rebuild a scope's projection. Reindex
// changes no authoritative content, but it is an operator action: v1 keeps it
// L1-only (the acceptance says "reindex admin/ops").
func (Policy) CanReindex(caller *identity.Identity) bool {
	if caller == nil {
		return false
	}
	return caller.Role == identity.RoleAdmin || caller.Role == identity.RoleManager
}

// isOwnHumanScope matches the caller's own human anchor. Identity carries the
// human name (Username) and the Matrix id; the human_uid alias (v1-compatible
// human:<mxid>, SCOPE-MODEL §4) is accepted through the same fields.
func isOwnHumanScope(caller *identity.Identity, info ScopeInfo) bool {
	if info.Kind != ScopeHuman {
		return false
	}
	for _, candidate := range []string{caller.Username, caller.MatrixUserID} {
		if candidate == "" {
			continue
		}
		if info.Owner == candidate || containsString(info.Members, candidate) {
			return true
		}
	}
	return false
}

// matchesCallerScope matches a team/project scope against the caller's
// accessible teams. Project membership facts (res.project_members) are not
// carried by the service identity yet; a project is visible when one of its
// participating teams intersects the caller's accessibleTeams or when the
// caller is listed in the scope member list. That approximation is a
// documented gap (README: "项目成员 ACL 未接 res.project_members").
func matchesCallerScope(caller *identity.Identity, info ScopeInfo) bool {
	switch info.Kind {
	case ScopeTeam:
		return caller.TeamMatches(info.Owner) || containsString(info.Members, caller.Username)
	case ScopeProject:
		return intersectsTeams(caller, info.Teams) || containsString(info.Members, caller.Username)
	default:
		return false
	}
}

// intersectsTeams reports whether any of scopeTeams is in the caller's
// accessible team set (L2 Teams wins, else the legacy single Team).
func intersectsTeams(caller *identity.Identity, scopeTeams []string) bool {
	for _, team := range scopeTeams {
		if caller.TeamMatches(team) {
			return true
		}
	}
	return false
}

// workerOwnsScope matches the worker's own agent anchor.
func workerOwnsScope(caller *identity.Identity, info ScopeInfo) bool {
	name := caller.WorkerName
	if name == "" {
		name = caller.Username
	}
	return name != "" && info.Owner == name
}

func containsString(list []string, value string) bool {
	if value == "" {
		return false
	}
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
