package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

// T-55: a project created under projects/<uid>/ must be discoverable by the
// read/lifecycle handlers, and an id already present under projects/<uid>/
// must conflict.
func TestCreateProject_UIDDuplicate409(t *testing.T) {
	store := ossfake.NewMemory()
	putProject(store, "projects/p1/meta.json", map[string]any{
		"project_id": "p1", "project_uid": "p1", "title": "P1", "status": "active", "plan_type": "dag", "team_id": "alpha-team",
	})
	h := newProjectTestHandler(t, store, team("alpha-team"))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects", strings.NewReader(`{"title":"Dup","project_id":"p1","team_id":"alpha-team"}`))
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	rec := httptest.NewRecorder()
	h.CreateProject(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d, want 409 for duplicate projects/<uid>/ id; body=%s", rec.Code, rec.Body.String())
	}
}

func TestCreateProject_NewProjectDiscoverable(t *testing.T) {
	store := ossfake.NewMemory()
	h := newProjectTestHandler(t, store, team("alpha-team"))

	create := httptest.NewRequest(http.MethodPost, "/api/v1/projects", strings.NewReader(`{"title":"New UID Project","team_id":"alpha-team"}`))
	create = withCaller(create, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	rec := httptest.NewRecorder()
	h.CreateProject(rec, create)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		ProjectID  string `json:"project_id"`
		ProjectUID string `json:"project_uid"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ProjectUID != created.ProjectID {
		t.Fatalf("create resp=%+v err=%v, want project_uid == project_id", created, err)
	}
	if _, err := store.GetObject(context.Background(), "projects/"+created.ProjectID+"/meta.json"); err != nil {
		t.Fatalf("meta not under projects/<uid>/: %v", err)
	}

	// Workflow read resolves the new location.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+created.ProjectID+"/workflow", nil)
	req.SetPathValue("id", created.ProjectID)
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	rec = httptest.NewRecorder()
	h.GetProjectWorkflow(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("workflow status=%d body=%s", rec.Code, rec.Body.String())
	}

	// ListProjects includes the new project for an admin.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	rec = httptest.NewRecorder()
	h.ListProjects(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), created.ProjectID) {
		t.Fatalf("list status=%d body=%s, want new project listed", rec.Code, rec.Body.String())
	}

	// A scoped team leader sees only their own team's projects/<uid>/.
	putProject(store, "projects/other-uid/meta.json", map[string]any{
		"project_id": "other-uid", "project_uid": "other-uid", "title": "Other", "status": "active", "plan_type": "dag", "team_id": "beta-team",
	})
	req = httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead", Teams: []string{"alpha-team"}})
	rec = httptest.NewRecorder()
	h.ListProjects(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("scoped list status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), created.ProjectID) {
		t.Fatalf("scoped list missing own team's projects/<uid>/ project: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "other-uid") {
		t.Fatalf("scoped list leaked another team's projects/<uid>/ project: %s", rec.Body.String())
	}
}
