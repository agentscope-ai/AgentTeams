package server

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// taskAssignmentMatchesAgent reports whether the task's protocol assigned_to
// names this external agent (CR name, MXID or Matrix localpart).
func taskAssignmentMatchesAgent(assigned string, agent *v1beta1.ExternalAgent) bool {
	if agent == nil || strings.TrimSpace(assigned) == "" {
		return false
	}
	assigned = strings.TrimPrefix(strings.TrimSpace(assigned), "user:")
	if assigned == agent.Name || (agent.Status.MatrixUserID != "" && assigned == agent.Status.MatrixUserID) {
		return true
	}
	if strings.HasPrefix(assigned, "@") {
		localpart := strings.TrimPrefix(assigned, "@")
		if idx := strings.Index(localpart, ":"); idx >= 0 {
			localpart = localpart[:idx]
		}
		return localpart == agent.Name || (agent.Spec.MatrixHandle != "" && localpart == agent.Spec.MatrixHandle)
	}
	return false
}

// assignedTaskRooms returns the Matrix rooms of non-terminal tasks currently
// assigned to the agent so unbind/revoke can remove room access where the
// controller knows how (the agent Status.RoomIDs only records exchange-time
// team rooms). Best effort: unknown/unavailable task state yields no rooms.
func (h *ExternalAgentHandler) assignedTaskRooms(ctx context.Context, agent *v1beta1.ExternalAgent) []string {
	if h.taskState == nil || agent == nil || agent.Name == "" {
		return nil
	}
	rooms := make([]string, 0)
	seen := map[string]bool{}
	teams, _ := h.listTaskTeams(ctx)
	for _, team := range teams {
		docs, err := h.taskState.ListTaskDocs(ctx, team)
		if err != nil {
			continue
		}
		for _, doc := range docs {
			var task map[string]any
			if json.Unmarshal(doc.Data, &task) != nil {
				continue
			}
			assigned, _ := task["assigned_to"].(string)
			if !taskAssignmentMatchesAgent(assigned, agent) {
				continue
			}
			status, _ := task["status"].(string)
			if taskStatusIsTerminal(status) {
				continue
			}
			room, _ := task["room_id"].(string)
			if strings.HasPrefix(room, "!") && !seen[room] {
				seen[room] = true
				rooms = append(rooms, room)
			}
		}
	}
	return rooms
}

// flagAssignedTasks marks non-terminal tasks still assigned to an unbound or
// revoked external agent so they do not remain silently assigned forever. It
// never changes the task state machine: it adds an auditable
// assignee_invalidated marker (reassign/pause remains a Leader/owner action).
func (h *ExternalAgentHandler) flagAssignedTasks(ctx context.Context, agent *v1beta1.ExternalAgent, reason string) int {
	if h.taskState == nil || agent == nil || agent.Name == "" {
		return 0
	}
	flagged := 0
	teams, _ := h.listTaskTeams(ctx)
	for _, team := range teams {
		docs, err := h.taskState.ListTaskDocs(ctx, team)
		if err != nil {
			continue
		}
		for _, doc := range docs {
			ok := false
			for attempt := 0; attempt < 3 && !ok; attempt++ {
				var task map[string]any
				if json.Unmarshal(doc.Data, &task) != nil {
					break
				}
				assigned, _ := task["assigned_to"].(string)
				if !taskAssignmentMatchesAgent(assigned, agent) {
					break
				}
				if status, _ := task["status"].(string); taskStatusIsTerminal(status) {
					break
				}
				if _, exists := task["assignee_invalidated"]; exists {
					ok = true
					break
				}
				task["assignee_invalidated"] = map[string]any{
					"agent":  agent.Name,
					"owner":  agent.Spec.OwnerHuman,
					"reason": reason,
					"at":     time.Now().UTC().Format(time.RFC3339),
				}
				next, merr := json.Marshal(task)
				if merr != nil {
					break
				}
				if _, cerr := h.taskState.CommitTaskMeta(ctx, doc.Key, next, doc.Version); cerr == nil {
					ok = true
					flagged++
					break
				}
				// Re-read on CAS conflict and retry.
				data, version, rerr := h.taskState.ReadTask(ctx, doc.Key)
				if rerr != nil {
					break
				}
				doc.Data, doc.Version = data, version
			}
		}
	}
	return flagged
}

// listTaskTeams returns every storage team plus the global (team-less) scope.
func (h *ExternalAgentHandler) listTaskTeams(ctx context.Context) ([]string, error) {
	var teams v1beta1.TeamList
	if err := h.client.List(ctx, &teams, client.InNamespace(h.namespace)); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(teams.Items)+1)
	out = append(out, "")
	for i := range teams.Items {
		out = append(out, teams.Items[i].Name)
	}
	return out, nil
}
