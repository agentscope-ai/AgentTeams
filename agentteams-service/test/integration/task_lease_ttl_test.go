//go:build integration

package integration

import (
	"context"
	"database/sql"
	"net/http"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestClaimLeaseTTLBounds(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	project := task.NewID()
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "ttl", Name: "TTL", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatal(err)
	}
	ids := []string{task.NewID(), task.NewID(), task.NewID(), task.NewID()}
	for _, id := range ids {
		if _, err := s.Create(ctx, &task.Task{ID: id, ProjectUID: project, Title: id}, task.Actor{Type: "human", ID: "h1"}); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(id, ttl string) (int, map[string]any) {
		return httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/claim", `{"holder_type":"worker","holder_id":"w1","ttl_seconds":`+ttl+`}`, nil)
	}
	if code, body := claim(ids[0], "30"); code != http.StatusBadRequest {
		t.Fatalf("ttl=30 = %d %v", code, body)
	}
	if code, body := claim(ids[1], "4000"); code != http.StatusBadRequest {
		t.Fatalf("ttl=4000 = %d %v", code, body)
	}
	if code, body := claim(ids[2], "0"); code != http.StatusOK {
		t.Fatalf("default ttl = %d %v", code, body)
	}
	var holder sql.NullString
	if err := s.DB.QueryRowContext(ctx, "SELECT lease_holder_id FROM tasks WHERE id = ?", ids[2]).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	if holder.String != "w1" {
		t.Fatalf("default-ttl claim holder = %q", holder.String)
	}
	if code, body := claim(ids[3], "3600"); code != http.StatusOK {
		t.Fatalf("ttl=3600 = %d %v", code, body)
	}
}
