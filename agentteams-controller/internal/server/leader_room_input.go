package server

import (
	"net/http"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// LeaderRoomInput checks whether the authenticated Leader owns this room and
// the sender is a registered Human. The Harness still enforces Matrix room
// membership and its existing sender policy before considering the input.
func (h *TaskRecoveryHandler) LeaderRoomInput(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	caller := authpkg.CallerFromContext(ctx)
	if caller == nil || caller.Role != authpkg.RoleTeamLeader || caller.Team == "" ||
		(caller.ServiceAccountNamespace != "" && caller.ServiceAccountNamespace != h.deps.Namespace) {
		writeError(w, http.StatusForbidden, "leader room input requires the owning team leader")
		return
	}
	room, sender := r.URL.Query().Get("roomId"), r.URL.Query().Get("sender")
	if !strings.HasPrefix(room, "!") || len(room) > 1024 || !strings.HasPrefix(sender, "@") || len(sender) > 1024 {
		writeError(w, http.StatusBadRequest, "valid room and sender IDs required")
		return
	}
	coordination := NewCoordinationHandler(h.deps)
	actor, err := h.worker(ctx, caller)
	if err != nil {
		writeError(w, http.StatusForbidden, "registered team leader required")
		return
	}
	team, err := coordination.memberTeam(ctx, actor.Name, "team_leader", caller.Team)
	if err != nil {
		writeError(w, http.StatusForbidden, "registered team leader required")
		return
	}
	for _, member := range team.Spec.WorkerMembers {
		if member.Role == "team_leader" && member.Name != actor.Name {
			writeError(w, http.StatusForbidden, "the team has multiple leaders")
			return
		}
	}
	result := struct {
		Eligible bool   `json:"eligible"`
		TaskID   string `json:"taskId,omitempty"`
	}{}
	if room != team.Status.TeamRoomID {
		binding, err := h.roomTaskBinding(ctx, room)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "task room binding unavailable")
			return
		}
		if binding == nil {
			httputil.WriteJSON(w, http.StatusOK, result)
			return
		}
		result.TaskID = binding.TaskID
	}
	var humans v1beta1.HumanList
	if err := h.deps.Client.List(ctx, &humans, client.InNamespace(h.deps.Namespace)); err != nil {
		writeError(w, http.StatusServiceUnavailable, "registered humans unavailable")
		return
	}
	for _, human := range humans.Items {
		if human.Status.MatrixUserID == sender && human.DeletionTimestamp.IsZero() {
			result.Eligible = true
			break
		}
	}
	httputil.WriteJSON(w, http.StatusOK, result)
}
