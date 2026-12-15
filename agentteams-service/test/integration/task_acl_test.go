//go:build integration

package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestEvaluateProjectACL(t *testing.T) {
	acl := &task.ProjectACL{
		OwnerType: "team", OwnerTeamID: "team-owner", OwnerID: "h-owner",
		Members: map[string]string{"h-owner": "owner", "m-view": "viewer", "m-write": "member", "m-rev": "reviewer"},
		Teams:   map[string]string{"team-rw": "rw", "team-ro": "ro"},
	}
	cases := []struct {
		name string
		c    task.Caller
		want task.Access
	}{
		{"system", task.Caller{ActorType: "system", ActorID: "admin"}, task.AccessAdmin},
		{"owner team without grant is not admin", task.Caller{ActorType: "leader", ActorID: "l", TeamUID: "team-owner"}, task.AccessNone},
		{"owner human", task.Caller{ActorType: "human", ActorID: "h-owner"}, task.AccessAdmin},
		{"viewer", task.Caller{ActorType: "human", ActorID: "m-view", TeamUID: "other"}, task.AccessRead},
		{"member", task.Caller{ActorType: "human", ActorID: "m-write"}, task.AccessWrite},
		{"reviewer", task.Caller{ActorType: "human", ActorID: "m-rev"}, task.AccessWrite},
		{"rw team", task.Caller{ActorType: "worker", ActorID: "w", TeamUID: "team-rw"}, task.AccessWrite},
		{"ro team", task.Caller{ActorType: "worker", ActorID: "w", TeamUID: "team-ro"}, task.AccessRead},
		{"stranger", task.Caller{ActorType: "worker", ActorID: "w", TeamUID: "nope"}, task.AccessNone},
		{"on behalf of owner is audit-only", task.Caller{ActorType: "manager", ActorID: "mgr", OnBehalfOfID: "h-owner"}, task.AccessNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := task.Evaluate(acl, tc.c); got != tc.want {
				t.Fatalf("access = %v, want %v", got, tc.want)
			}
		})
	}
}

func newACLTaskHTTP(t *testing.T) (*httptest.Server, *task.Store) {
	t.Helper()
	s, _ := newTaskStore(t)
	h := &task.Handler{Store: s, ACL: task.NewACLEvaluator(s)}
	mux := http.NewServeMux()
	h.Register(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts, s
}

func aclHeaders(actorType, actor, team string) map[string]string {
	h := map[string]string{"X-Atf-Actor-Type": actorType, "X-Atf-Actor": actor}
	if team != "" {
		h["X-Atf-Team"] = team
	}
	return h
}

func TestACLEnforcementHTTP(t *testing.T) {
	ctx := context.Background()
	ts, s := newACLTaskHTTP(t)
	if _, err := s.Res.ExecContext(ctx,
		"INSERT IGNORE INTO humans (human_uid, username, human_json, updated_at) VALUES (?, ?, '{}', NOW(6))",
		"01ARZ3NDEKTSV4RRFFQ69G5FAY", "h-owner"); err != nil {
		t.Fatalf("seed human: %v", err)
	}
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "acl", Name: "ACL", OwnerScope: "team", OwnerTeamID: "team-owner"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatalf("project: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO project_teams (project_uid, team_uid, access_mode, version, created_at, updated_at) VALUES (?, ?, ?, 1, NOW(6), NOW(6))", project, "team-rw", "rw"); err != nil {
		t.Fatalf("team rw: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO project_teams (project_uid, team_uid, access_mode, version, created_at, updated_at) VALUES (?, ?, ?, 1, NOW(6), NOW(6))", project, "team-ro", "ro"); err != nil {
		t.Fatalf("team ro: %v", err)
	}
	for _, id := range []string{"t1", "t2", "t3"} {
		if _, err := s.Create(ctx, &task.Task{ID: id, ProjectUID: project, Title: id}, task.Actor{Type: "system", ID: "admin"}); err != nil {
			t.Fatalf("task %s: %v", id, err)
		}
	}
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/t1/start", "", aclHeaders("worker", "w1", "team-owner"))
	if code != http.StatusOK {
		t.Fatalf("owner start = %d %v", code, body)
	}
	code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/t2", "", aclHeaders("worker", "w2", "team-ro"))
	if code != http.StatusOK {
		t.Fatalf("ro read = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/t2/start", "", aclHeaders("worker", "w2", "team-ro"))
	if code != http.StatusForbidden {
		t.Fatalf("ro write = %d", code)
	}
	code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/t2", "", aclHeaders("worker", "w3", "team-x"))
	if code != http.StatusNotFound {
		t.Fatalf("stranger read = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/t3/start", "", aclHeaders("worker", "w4", "team-rw"))
	if code != http.StatusOK {
		t.Fatalf("rw start = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/t2/start", "", aclHeaders("system", "controller", ""))
	if code != http.StatusOK {
		t.Fatalf("admin start = %d", code)
	}
	code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks", "", aclHeaders("worker", "w1", "team-owner"))
	if code != http.StatusForbidden {
		t.Fatalf("unscoped list = %d", code)
	}
	extHeaders := aclHeaders("external", "ext-worker", "")
	extHeaders["X-Atf-Teams"] = "team-owner,team-rw"
	code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks", "", extHeaders)
	if code != http.StatusOK {
		t.Fatalf("external unscoped list = %d", code)
	}
	code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks?project_uid="+project, "", aclHeaders("worker", "w1", "team-owner"))
	if code != http.StatusOK {
		t.Fatalf("scoped list = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/projects/"+project+"/pause", `{"source":"user"}`, aclHeaders("worker", "w2", "team-ro"))
	if code != http.StatusForbidden {
		t.Fatalf("ro pause = %d", code)
	}
	// Project-level lifecycle transitions are owner/admin only; the owner
	// team's rw grant is contributor (write), never admin.
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/projects/"+project+"/pause", `{"source":"user"}`, aclHeaders("worker", "w1", "team-rw"))
	if code != http.StatusForbidden {
		t.Fatalf("rw pause = %d, want 403", code)
	}
	// The owner team's rw grant is contributor (write), never admin: an
	// ACL replacement is still refused for its worker.
	code, _ = httpJSON(t, http.MethodPut, ts.URL+"/api/v1/projects/"+project+"/acl", `{"members":[],"teams":[]}`, aclHeaders("worker", "w1", "team-owner"))
	if code != http.StatusForbidden {
		t.Fatalf("owner-team contributor acl put = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", `{"project_key":"acl2","name":"ACL2","owner_team_id":"team-rw","owner_human_uid":"h-owner","project_room_id":"!acl2-room:seekdb.test","project_room_kind":"project_room"}`, aclHeaders("worker", "w1", "team-rw"))
	if code != http.StatusCreated {
		t.Fatalf("own-team create = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/projects", `{"project_key":"acl3","name":"ACL3","owner_team_id":"team-ro","owner_human_uid":"h-owner","project_room_id":"!acl3-room:seekdb.test","project_room_kind":"project_room"}`, aclHeaders("worker", "w1", "team-rw"))
	if code != http.StatusForbidden {
		t.Fatalf("cross-team create = %d", code)
	}
}
