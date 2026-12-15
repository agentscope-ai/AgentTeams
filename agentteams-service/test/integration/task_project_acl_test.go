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
