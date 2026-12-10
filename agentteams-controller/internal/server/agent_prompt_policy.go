package server

import (
	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

// leaderPromptEditAllowed decides the narrow delegated prompt-edit operation.
// The HTTP handler must supply the authenticated Leader and current Team and
// Human CRs from the Controller. verifiedMatrixSender must come from a trusted
// current request/authorization binding, NEVER from a model argument, free
// text, a claimed sender, or an arbitrary previous event. This predicate is
// not itself an event verification or authorization-token implementation.
// Missing or ambiguous provenance must be rejected before invoking it.
func leaderPromptEditAllowed(team *v1beta1.Team, actor *authpkg.CallerIdentity, workerName string,
	origin *v1beta1.Human, verifiedMatrixSender string) bool {
	if team == nil || !team.DeletionTimestamp.IsZero() || actor == nil || actor.Role != authpkg.RoleTeamLeader ||
		!actor.TeamMatches(team.Name) || !team.Spec.AllowsLeaderPromptEdit(actor.Username, workerName) {
		return false
	}
	if origin == nil || origin.Name == "" || !origin.DeletionTimestamp.IsZero() || verifiedMatrixSender == "" ||
		origin.Status.MatrixUserID != verifiedMatrixSender {
		return false
	}
	if origin.Labels[v1beta1.LabelSystemAdmin] == "true" || origin.Spec.PermissionLevel == 1 {
		return true
	}
	return teamAdminHuman(team, origin)
}
