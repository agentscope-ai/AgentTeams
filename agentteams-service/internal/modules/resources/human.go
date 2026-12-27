package resources

import (
	"context"
	"encoding/json"
	"fmt"
)

// SystemAdminLabel marks an L1 human in the controller (v1beta1.LabelSystemAdmin).
const SystemAdminLabel = "agentteams.io/system-admin"

// HumanStore is the R2-4d read face for the humans projection.
type HumanStore interface {
	GetHumanByUsername(ctx context.Context, username string) (*HumanRecord, error)
	ListHumans(ctx context.Context) ([]*HumanRecord, error)
}

// HumanDocument is the subset of a controller Human CR the response needs.
type HumanDocument struct {
	Metadata struct {
		Name        string            `json:"name"`
		UID         string            `json:"uid,omitempty"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations,omitempty"`
	} `json:"metadata"`
	Spec struct {
		DisplayName         string                `json:"displayName"`
		Username            string                `json:"username,omitempty"`
		Email               string                `json:"email,omitempty"`
		PermissionLevel     int                   `json:"permissionLevel"`
		AccessibleTeams     []string              `json:"accessibleTeams,omitempty"`
		AccessibleWorkers   []string              `json:"accessibleWorkers,omitempty"`
		Capabilities        []string              `json:"capabilities,omitempty"`
		Note                string                `json:"note,omitempty"`
		ModelAccess         *ModelAccessSpec      `json:"modelAccess,omitempty"`
		CanCreateTeams      bool                  `json:"canCreateTeams,omitempty"`
		MaxTeams            int                   `json:"maxTeams,omitempty"`
		CanCreateWorkers    bool                  `json:"canCreateWorkers,omitempty"`
		MaxWorkers          int                   `json:"maxWorkers,omitempty"`
		WorkspaceFileAccess string                `json:"workspaceFileAccess,omitempty"`
		WorkspaceQuotaBytes *int64                `json:"workspaceQuotaBytes,omitempty"`
		WorkspaceAccess     *HumanWorkspaceAccess `json:"workspaceAccess,omitempty"`
		IdentitySource      json.RawMessage       `json:"identitySource,omitempty"`
	} `json:"spec"`
	Status struct {
		Phase           string            `json:"phase,omitempty"`
		MatrixUserID    string            `json:"matrixUserID,omitempty"`
		InitialPassword string            `json:"initialPassword,omitempty"`
		Rooms           []string          `json:"rooms,omitempty"`
		ManagerRooms    map[string]string `json:"managerRooms,omitempty"`
		Message         string            `json:"message,omitempty"`
	} `json:"status"`
}

// ModelAccess types mirror v1beta1 so JSON field order matches the controller.
type ModelAccessSpec struct {
	Scopes []ModelAccessScope `json:"scopes,omitempty"`
}

type ModelAccessScope struct {
	Role      string              `json:"role,omitempty"`
	Table     string              `json:"table,omitempty"`
	Main      *ModelAccessSurface `json:"main,omitempty"`
	Spawn     *ModelAccessSurface `json:"spawn,omitempty"`
	CodingCli []ModelAccessCli    `json:"codingCli,omitempty"`
}

type ModelAccessSurface struct {
	Entries []ModelAccessEntry `json:"entries,omitempty"`
	Inherit *bool              `json:"inherit,omitempty"`
}

type ModelAccessCli struct {
	CLI     string             `json:"cli"`
	Entries []ModelAccessEntry `json:"entries,omitempty"`
	Inherit *bool              `json:"inherit,omitempty"`
}

type ModelAccessEntry struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// HumanResponse mirrors the controller HumanResponse field for field.
type HumanResponse struct {
	PasswordResetAvailable bool                  `json:"passwordResetAvailable,omitempty"`
	SystemAdmin            bool                  `json:"systemAdmin,omitempty"`
	Name                   string                `json:"name"`
	Phase                  string                `json:"phase"`
	DisplayName            string                `json:"displayName"`
	Email                  string                `json:"email,omitempty"`
	PermissionLevel        int                   `json:"permissionLevel"`
	AccessibleTeams        []string              `json:"accessibleTeams,omitempty"`
	AccessibleWorkers      []string              `json:"accessibleWorkers,omitempty"`
	Capabilities           []string              `json:"capabilities,omitempty"`
	Note                   string                `json:"note,omitempty"`
	MatrixUserID           string                `json:"matrixUserID,omitempty"`
	InitialPassword        string                `json:"initialPassword,omitempty"`
	Rooms                  []string              `json:"rooms,omitempty"`
	Message                string                `json:"message,omitempty"`
	ModelAccess            *ModelAccessSpec      `json:"modelAccess,omitempty"`
	CanCreateTeams         bool                  `json:"canCreateTeams,omitempty"`
	MaxTeams               int                   `json:"maxTeams,omitempty"`
	CanCreateWorkers       bool                  `json:"canCreateWorkers,omitempty"`
	MaxWorkers             int                   `json:"maxWorkers,omitempty"`
	WorkspaceFileAccess    string                `json:"workspaceFileAccess,omitempty"`
	WorkspaceQuotaBytes    *int64                `json:"workspaceQuotaBytes,omitempty"`
	WorkspaceAccess        *HumanWorkspaceAccess `json:"workspaceAccess,omitempty"`
}

// HumanSummaryView is the fields=summary projection.
type HumanSummaryView struct {
	Name            string `json:"name"`
	Phase           string `json:"phase"`
	DisplayName     string `json:"displayName"`
	Email           string `json:"email,omitempty"`
	PermissionLevel int    `json:"permissionLevel"`
	MatrixUserID    string `json:"matrixUserID,omitempty"`
	Message         string `json:"message,omitempty"`
}

func (r HumanResponse) SummaryView() HumanSummaryView {
	return HumanSummaryView{
		Name: r.Name, Phase: r.Phase, DisplayName: r.DisplayName,
		Email: r.Email, PermissionLevel: r.PermissionLevel,
		MatrixUserID: r.MatrixUserID, Message: r.Message,
	}
}

// Response renders the projection. detail includes the one-shot
// initialPassword; list responses must pass false (controller
// humanListToResponse).
func (r *HumanRecord) Response(detail bool) HumanResponse {
	return r.response(detail, false)
}

// ResponseForRead renders a response with the deployment's password-reset
// capability. Human read cutover is served by this package, so the capability
// has to travel from the controller with the request.
func (r *HumanRecord) ResponseForRead(detail, passwordResetEnabled bool) HumanResponse {
	return r.response(detail, passwordResetEnabled)
}

func (r *HumanRecord) response(detail, passwordResetEnabled bool) HumanResponse {
	var doc HumanDocument
	if len(r.Document) > 0 {
		_ = json.Unmarshal(r.Document, &doc)
	}
	name := doc.Metadata.Name
	if name == "" {
		name = r.Username
	}
	phase := doc.Status.Phase
	if phase == "" {
		phase = "Pending"
	}
	resp := HumanResponse{
		SystemAdmin:         doc.Metadata.Labels[SystemAdminLabel] == "true",
		Name:                name,
		Phase:               phase,
		DisplayName:         doc.Spec.DisplayName,
		Email:               doc.Spec.Email,
		PermissionLevel:     doc.Spec.PermissionLevel,
		AccessibleTeams:     doc.Spec.AccessibleTeams,
		AccessibleWorkers:   doc.Spec.AccessibleWorkers,
		Capabilities:        doc.Spec.Capabilities,
		Note:                doc.Spec.Note,
		MatrixUserID:        doc.Status.MatrixUserID,
		Rooms:               doc.Status.Rooms,
		Message:             doc.Status.Message,
		ModelAccess:         doc.Spec.ModelAccess,
		CanCreateTeams:      doc.Spec.CanCreateTeams,
		MaxTeams:            doc.Spec.MaxTeams,
		CanCreateWorkers:    doc.Spec.CanCreateWorkers,
		MaxWorkers:          doc.Spec.MaxWorkers,
		WorkspaceFileAccess: doc.Spec.WorkspaceFileAccess,
		WorkspaceQuotaBytes: doc.Spec.WorkspaceQuotaBytes,
		WorkspaceAccess:     doc.Spec.WorkspaceAccess,
	}
	if detail {
		resp.InitialPassword = doc.Status.InitialPassword
	}
	hasIdentitySource := len(doc.Spec.IdentitySource) > 0 && string(doc.Spec.IdentitySource) != "null"
	resp.PasswordResetAvailable = passwordResetEnabled && !resp.SystemAdmin &&
		!hasIdentitySource && resp.MatrixUserID != ""
	return resp
}

// ListHumans returns every human projection ordered by username.
// humanSelectFrom hides tombstoned humans (R2-5a delete path).
const humanSelectFrom = " FROM humans h LEFT JOIN human_deletions d ON d.human_uid = h.human_uid WHERE d.human_uid IS NULL"

func (s *SQLStore) ListHumans(ctx context.Context) ([]*HumanRecord, error) {
	rows, err := s.DB.QueryContext(ctx,
		"SELECT h.human_uid, h.username, h.human_json"+humanSelectFrom+" ORDER BY h.username ASC")
	if err != nil {
		return nil, fmt.Errorf("resources: list humans: %w", err)
	}
	defer rows.Close()
	var out []*HumanRecord
	for rows.Next() {
		rec := &HumanRecord{}
		if err := rows.Scan(&rec.HumanUID, &rec.Username, &rec.Document); err != nil {
			return nil, fmt.Errorf("resources: list humans: %w", err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resources: list humans: %w", err)
	}
	return out, nil
}

var _ HumanStore = (*SQLStore)(nil)
