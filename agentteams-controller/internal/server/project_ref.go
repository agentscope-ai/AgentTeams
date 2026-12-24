package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// projectDocIdentityKeys are the fields a project document may expose as its
// identity. project_uid is the canonical service identity (26-char ULID);
// project_key is the readable owner-scoped key; project_id is the legacy
// protocol name (which the R1 read-back fills with the row's project_uid).
var projectDocIdentityKeys = []string{"project_uid", "project_key", "project_id"}

// projectDocMatchesRef reports whether ref addresses the project described by
// document (canonical uid, readable key, or legacy protocol id).
func projectDocMatchesRef(project map[string]any, ref string) bool {
	ref = strings.TrimSpace(ref)
	if ref == "" || project == nil {
		return false
	}
	for _, key := range projectDocIdentityKeys {
		if v := coordinationString(project, key); v != "" && v == ref {
			return true
		}
	}
	return false
}

// projectDocIsServiceView reports whether project is a service project view
// (it carries project_uid). Such a document was fetched by the service read
// with ref already resolved through uid -> key -> alias, so the ref need not
// string-equal project_uid (an alias never does).
func projectDocIsServiceView(project map[string]any) bool {
	return coordinationString(project, "project_uid") != ""
}

// resolveProjectUID resolves a project reference (project_uid, legacy project
// key, or work.project_aliases alias) to the canonical project_uid through
// the service-backed project read. A reference that matches more than one
// project in the addressable scopes returns ErrProjectRefAmbiguous (the
// service answers 409); an unavailable reader or an unknown reference returns
// ("", nil) so the caller keeps its raw value and fails closed on the next gate.
func (h *ProjectHandler) resolveProjectUID(ctx context.Context, ref string) (string, error) {
	if h == nil || h.taskForgeReader == nil || strings.TrimSpace(ref) == "" {
		return "", nil
	}
	claims := taskforge.Claims{
		ActorType: taskforge.ActorSystem,
		ActorID:   "controller-task-state",
		Audience:  h.taskForgeClaimsAudience,
		IssuedAt:  time.Now().Unix(),
	}
	data, err := h.taskForgeReader.GetProjectMeta(taskforge.WithClaims(ctx, claims), strings.TrimSpace(ref))
	if err != nil {
		if taskforge.HTTPStatus(err) == http.StatusConflict {
			return "", fmt.Errorf("%w: project %q", ErrProjectRefAmbiguous, strings.TrimSpace(ref))
		}
		return "", nil
	}
	var p struct {
		ProjectUID string `json:"project_uid"`
	}
	if json.Unmarshal(data, &p) != nil || strings.TrimSpace(p.ProjectUID) == "" {
		return "", nil
	}
	return strings.TrimSpace(p.ProjectUID), nil
}
