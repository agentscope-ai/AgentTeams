package service

import (
	"regexp"
	"strings"
	"unicode"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

var CoordinationSafeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func StorageTeamSafe(team string) bool {
	return team != "" && team != "." && team != ".." && strings.TrimSpace(team) == team &&
		!strings.ContainsAny(team, "/\\") && strings.IndexFunc(team, unicode.IsControl) < 0
}

func TeamTaskMetaKey(team, taskID string) string {
	return "teams/" + team + "/shared/tasks/" + taskID + "/meta.json"
}

func TeamAdminHuman(team *v1.Team, human *v1.Human) bool {
	admin := team.Spec.Admin
	return admin != nil && admin.Name == human.Name && (admin.MatrixUserID == "" || admin.MatrixUserID == human.Status.MatrixUserID)
}
