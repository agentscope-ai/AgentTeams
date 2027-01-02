//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestProjectACLControlPlane(t *testing.T) {
	ctx := context.Background()
	ts, s := newACLTaskHTTP(t)
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAC"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "aclcp", Name: "ACLCP", OwnerScope: "team", OwnerTeamID: "team-owner"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatal(err)
	}
	admin := aclHeaders("system", "controller", "")
	putBody := `{"members":[{"principal_uid":"m1","role":"reviewer"},{"principal_uid":"m2","role":"viewer"}],"teams":[{"team_uid":"team-rw","access_mode":"rw"},{"team_uid":"team-ro","access_mode":"ro"}]}`
	code, body := httpJSON(t, http.MethodPut, ts.URL+"/api/v1/projects/"+project+"/acl", putBody, admin)
	if code != http.StatusOK {
		t.Fatalf("put acl = %d %v", code, body)
	}
	if v, _ := body["acl_version"].(float64); v != 2 {
		t.Fatalf("acl_version = %v (%v)", body["acl_version"], body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/projects/"+project+"/acl", "", aclHeaders("worker", "w-ro", "team-ro"))
	if code != http.StatusOK {
		t.Fatalf("get acl = %d %v", code, body)
	}
	members, _ := body["members"].([]any)
	teams, _ := body["teams"].([]any)
	if len(members) != 2 || len(teams) != 2 {
		t.Fatalf("members=%v teams=%v", members, teams)
	}
	code, _ = httpJSON(t, http.MethodPut, ts.URL+"/api/v1/projects/"+project+"/acl", `{"members":[],"teams":[]}`, aclHeaders("worker", "w-ro", "team-ro"))
	if code != http.StatusForbidden {
		t.Fatalf("ro put = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPut, ts.URL+"/api/v1/projects/"+project+"/acl", `{"members":[{"principal_uid":"m1","role":"wizard"}],"teams":[]}`, admin)
	if code != http.StatusBadRequest {
		t.Fatalf("invalid role = %d", code)
	}
	code, body = httpJSON(t, http.MethodPut, ts.URL+"/api/v1/projects/"+project+"/acl", `{"members":[{"principal_uid":"m3","role":"member"}],"teams":[{"team_uid":"team-rw","access_mode":"rw"}]}`, admin)
	if code != http.StatusOK {
		t.Fatalf("admin put legacy member role = %d %v", code, body)
	}
	if mems, _ := body["members"].([]any); len(mems) == 1 {
		if m, _ := mems[0].(map[string]any); m["role"] != "contributor" {
			t.Fatalf("legacy member role was not normalized: %v", m)
		}
	}
	if v, _ := body["acl_version"].(float64); v != 3 {
		t.Fatalf("acl_version after owner put = %v", body["acl_version"])
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM project_acl_audit WHERE project_uid = ? AND action = 'acl.update'", project).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("audit rows = %d", n)
	}
	var before string
	if err := s.DB.QueryRowContext(ctx, "SELECT CAST(before_json AS CHAR) FROM project_acl_audit WHERE project_uid = ? ORDER BY id DESC LIMIT 1", project).Scan(&before); err != nil {
		t.Fatal(err)
	}
	var snap map[string]any
	if err := json.Unmarshal([]byte(before), &snap); err != nil {
		t.Fatalf("audit json: %v (%s)", err, before)
	}
	if snap["acl_version"] == nil {
		t.Fatalf("audit snapshot = %v", snap)
	}
}

func TestProjectACLReplaceSyncsProjectOwner(t *testing.T) {
	ctx := context.Background()
	ts, s := newACLTaskHTTP(t)
	admin := aclHeaders("system", "controller", "")
	ownerOf := func(project string) (string, string) {
		t.Helper()
		var ownerType, ownerID string
		if err := s.DB.QueryRowContext(ctx,
			"SELECT COALESCE(owner_type,''), COALESCE(owner_id,'') FROM projects WHERE project_uid = ?", project).
			Scan(&ownerType, &ownerID); err != nil {
			t.Fatal(err)
		}
		return ownerType, ownerID
	}

	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	for i, owner := range []string{"owner-a", "owner-b"} {
		if _, err := s.Res.ExecContext(ctx, "INSERT IGNORE INTO humans (human_uid, username, human_json, updated_at) VALUES (?, ?, '{}', NOW(6))", "01ARZ3NDEKTSV4RRFFQ69G5FA"+string(rune('A'+i)), owner); err != nil {
			t.Fatalf("seed human %s: %v", owner, err)
		}
	}
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "aclowner", Name: "ACLOwner", OwnerScope: "team", OwnerTeamID: "team-owner"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatal(err)
	}
	code, body := httpJSON(t, http.MethodPut, ts.URL+"/api/v1/projects/"+project+"/acl",
		`{"members":[{"principal_uid":"owner-a","role":"owner"}],"teams":[]}`, admin)
	if code != http.StatusOK {
		t.Fatalf("add owner = %d %v", code, body)
	}
	if ownerType, ownerID := ownerOf(project); ownerType != "human" || ownerID != "owner-a" {
		t.Fatalf("projects owner after add = (%q, %q), want (human, owner-a)", ownerType, ownerID)
	}

	code, body = httpJSON(t, http.MethodPut, ts.URL+"/api/v1/projects/"+project+"/acl",
		`{"members":[{"principal_uid":"owner-b","role":"owner"},{"principal_uid":"owner-a","role":"admin"}],"teams":[]}`, admin)
	if code != http.StatusOK {
		t.Fatalf("replace owner = %d %v", code, body)
	}
	if ownerType, ownerID := ownerOf(project); ownerType != "human" || ownerID != "owner-b" {
		t.Fatalf("projects owner after replacement = (%q, %q), want (human, owner-b)", ownerType, ownerID)
	}

	const ownerless = "01ARZ3NDEKTSV4RRFFQ69G5FAX"
	if _, err := s.CreateProject(ctx, &task.Project{UID: ownerless, Key: "aclnoowner", Name: "ACLNoOwner", OwnerScope: "team", OwnerTeamID: "team-owner"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatal(err)
	}
	code, body = httpJSON(t, http.MethodPut, ts.URL+"/api/v1/projects/"+ownerless+"/acl",
		`{"members":[{"principal_uid":"m1","role":"admin"}],"teams":[]}`, admin)
	if code != http.StatusOK {
		t.Fatalf("ownerless replacement = %d %v", code, body)
	}
	if ownerType, ownerID := ownerOf(ownerless); ownerType != "" || ownerID != "" {
		t.Fatalf("ownerless projects owner = (%q, %q), want empty", ownerType, ownerID)
	}
}
