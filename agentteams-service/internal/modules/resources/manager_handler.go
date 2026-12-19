package resources

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

// ManagerStore is the read face for the Manager projection.
type ManagerStore interface {
	GetManager(ctx context.Context, name string) (*ManagerRecord, error)
	ListManagers(ctx context.Context) ([]*ManagerRecord, error)
}

// ManagerResponse mirrors the controller ManagerResponse field for field.
type ManagerResponse struct {
	ApprovalMode      string            `json:"approvalMode,omitempty"`
	Ready             bool              `json:"ready"`
	Name              string            `json:"name"`
	Phase             string            `json:"phase"`
	State             string            `json:"state,omitempty"`
	Model             string            `json:"model,omitempty"`
	ModelProvider     string            `json:"modelProvider,omitempty"`
	Runtime           string            `json:"runtime,omitempty"`
	RuntimeDeprecated bool              `json:"runtimeDeprecated,omitempty"`
	Image             string            `json:"image,omitempty"`
	MatrixUserID      string            `json:"matrixUserID,omitempty"`
	RoomID            string            `json:"roomID,omitempty"`
	Version           string            `json:"version,omitempty"`
	Message           string            `json:"message,omitempty"`
	WelcomeSent       bool              `json:"welcomeSent"`
	Env               map[string]string `json:"env,omitzero"`
	EnvEditable       bool              `json:"envEditable,omitempty"`
}

// ManagerListResponse is the controller-shaped list envelope.
type ManagerListResponse struct {
	Managers []ManagerResponse `json:"managers"`
	Total    int               `json:"total"`
}

func (r *ManagerRecord) response(detail bool) ManagerResponse {
	var doc managerDocument
	if len(r.Document) > 0 {
		_ = json.Unmarshal(r.Document, &doc)
	}
	name := doc.Metadata.Name
	if name == "" {
		name = r.Name
	}
	phase := doc.Status.Phase
	if phase == "" {
		phase = "Pending"
	}
	state := ""
	if doc.Spec.State != nil {
		state = *doc.Spec.State
	}
	if state == "" {
		state = "Running"
	}
	resp := ManagerResponse{
		ApprovalMode:      doc.Spec.ApprovalMode,
		Ready:             doc.Status.Ready,
		Name:              name,
		Phase:             phase,
		State:             state,
		Model:             doc.Spec.Model,
		ModelProvider:     doc.Spec.ModelProvider,
		Runtime:           doc.Spec.Runtime,
		RuntimeDeprecated: strings.EqualFold(doc.Spec.Runtime, "copaw"),
		Image:             doc.Spec.Image,
		MatrixUserID:      doc.Status.MatrixUserID,
		RoomID:            doc.Status.RoomID,
		Version:           doc.Status.Version,
		Message:           doc.Status.Message,
		WelcomeSent:       doc.Status.WelcomeSent,
	}
	if detail {
		resp.Env = doc.Spec.Env
		if resp.Env == nil {
			resp.Env = map[string]string{}
		}
		resp.EnvEditable = true
	}
	return resp
}

// managerRoomID mirrors the controller's caller-specific Manager room rule:
// service identities keep status.roomID; a human caller with a matching L1
// identity gets the systemAdmin room or their own managerRooms entry, never
// another administrator's DM. A stale/unmatched caller hides the room.
func (h *Handler) managerRoomID(r *http.Request, caller *identity.Identity, managerName, statusRoomID string) string {
	if caller == nil || caller.MatrixUserID == "" {
		return statusRoomID
	}
	if h.Humans == nil || caller.Username == "" {
		return ""
	}
	human, err := h.Humans.GetHumanByUsername(r.Context(), caller.Username)
	if err != nil || human == nil {
		return ""
	}
	var doc HumanDocument
	if len(human.Document) > 0 {
		if err := json.Unmarshal(human.Document, &doc); err != nil {
			return ""
		}
	}
	if doc.Spec.PermissionLevel != 1 || doc.Status.MatrixUserID != caller.MatrixUserID {
		return ""
	}
	if doc.Metadata.Labels[SystemAdminLabel] == "true" {
		return statusRoomID
	}
	return doc.Status.ManagerRooms[managerName]
}

func (h *Handler) managerResponse(r *http.Request, caller *identity.Identity, rec *ManagerRecord, detail bool) ManagerResponse {
	resp := rec.response(detail)
	resp.RoomID = h.managerRoomID(r, caller, resp.Name, resp.RoomID)
	return resp
}

func (h *Handler) listManagers(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "manager.list", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return
	}
	if !CanListManagers(caller) {
		h.fail(w, r, caller, "manager.list", http.StatusForbidden, httputil.CodeForbidden,
			"authorization denied: manager read is admin/manager only")
		return
	}
	h.refreshManagers(r)
	records, err := h.Managers.ListManagers(r.Context())
	if err != nil {
		h.logger().Error("list managers failed", "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "manager.list", http.StatusInternalServerError, httputil.CodeInternal, "list managers: internal error")
		return
	}
	out := make([]ManagerResponse, 0, len(records))
	for _, rec := range records {
		out = append(out, h.managerResponse(r, caller, rec, false))
	}
	httputil.WriteJSON(w, http.StatusOK, ManagerListResponse{Managers: out, Total: len(out)})
}

// deleteManager is the native Manager DELETE path: service tombstone +
// outbox manager_deprovision. Create/update remain on the A1 proxy until
// their native write path lands.
func (h *Handler) deleteManager(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "manager.delete", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return
	}
	if !CanListManagers(caller) {
		h.fail(w, r, caller, "manager.delete", http.StatusForbidden, httputil.CodeForbidden,
			"authorization denied: manager delete is admin/manager only")
		return
	}
	name := r.PathValue("name")
	if name == "" {
		h.fail(w, r, caller, "manager.delete", http.StatusBadRequest, httputil.CodeInvalidName, "manager name is required")
		return
	}
	if h.ManagerDelete == nil {
		h.fail(w, r, caller, "manager.delete", http.StatusInternalServerError, httputil.CodeInternal, "manager delete is not configured")
		return
	}
	err := h.ManagerDelete.SoftDeleteManager(r.Context(), name)
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, caller, "manager.delete", http.StatusNotFound, httputil.CodeNotFound, "delete manager: not found")
		return
	}
	if err != nil {
		h.logger().Error("delete manager failed", "manager", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "manager.delete", http.StatusInternalServerError, httputil.CodeInternal, "delete manager: internal error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) getManager(w http.ResponseWriter, r *http.Request) {
	caller := identity.FromContext(r.Context())
	if caller == nil {
		h.fail(w, r, nil, "manager.get", http.StatusUnauthorized, httputil.CodeUnauthenticated, "invalid or missing bearer token")
		return
	}
	if !CanListManagers(caller) {
		h.fail(w, r, caller, "manager.get", http.StatusForbidden, httputil.CodeForbidden,
			"authorization denied: manager read is admin/manager only")
		return
	}
	name := r.PathValue("name")
	h.refreshManager(r, name)
	rec, err := h.Managers.GetManager(r.Context(), name)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			h.fail(w, r, caller, "manager.get", http.StatusNotFound, httputil.CodeNotFound, "get manager: not found")
			return
		}
		h.logger().Error("get manager failed", "manager", name, "err", err, "request_id", httputil.RequestID(r))
		h.fail(w, r, caller, "manager.get", http.StatusInternalServerError, httputil.CodeInternal, "get manager: internal error")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, h.managerResponse(r, caller, rec, true))
}
