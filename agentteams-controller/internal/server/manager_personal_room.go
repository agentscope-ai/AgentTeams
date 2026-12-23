package server

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/modelhealth"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Manager responses carry the authenticated Human's room, never another
// administrator's DM. Service identities keep the infrastructure room ID.
func (h *ResourceHandler) managerResponseForCaller(r *http.Request, manager *v1beta1.Manager) ManagerResponse {
	response := managerToResponse(manager)
	caller := auth.CallerFromContext(r.Context())
	if caller == nil || caller.MatrixUserID == "" {
		return response
	}
	response.RoomID = ""
	var human v1beta1.Human
	reader := h.apiReader
	if reader == nil {
		reader = h.client
	}
	if err := reader.Get(r.Context(), client.ObjectKey{Name: caller.Username, Namespace: h.namespace}, &human); err != nil {
		return response
	}
	if !human.DeletionTimestamp.IsZero() || human.Spec.PermissionLevel != 1 || human.Status.MatrixUserID != caller.MatrixUserID {
		return response
	}
	if human.Labels[v1beta1.LabelSystemAdmin] == "true" {
		response.RoomID = manager.Status.RoomID
		if h.oss != nil && r.Method == http.MethodGet {
			// Do not let an unavailable diagnostic delay lifecycle queries.
			ctx, cancel := context.WithTimeout(r.Context(), 500*time.Millisecond)
			defer cancel()
			var health modelhealth.State
			if data, err := h.oss.GetObject(ctx, "agents/manager/model-health.json"); err == nil && json.Unmarshal(data, &health) == nil {
				for _, item := range health.Reminders {
					if item.Recipient == caller.MatrixUserID {
						response.ModelHealthReminders = append(response.ModelHealthReminders, item)
					}
				}
			}
		}
	} else {
		response.RoomID = human.Status.ManagerRooms[manager.Name]
	}
	return response
}
