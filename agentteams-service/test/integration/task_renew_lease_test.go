//go:build integration

package integration

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestRenewLease(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	project := task.NewID()
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "renew-" + project, Name: "R", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatal(err)
	}
	id := task.NewID()
	if _, err := s.Create(ctx, &task.Task{ID: id, ProjectUID: project, Title: "renew"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatal(err)
	}
	if code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/claim", `{"holder_type":"worker","holder_id":"w1","ttl_seconds":600}`, nil); code != http.StatusOK {
		t.Fatalf("claim = %d %v", code, body)
	}
	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/renew", `{"holder_type":"worker","holder_id":"w1","ttl_seconds":3600}`, nil)
	if code != http.StatusOK {
		t.Fatalf("renew = %d %v", code, body)
	}
	if v, _ := body["version"].(float64); v < 3 {
		t.Fatalf("version after renew = %v", body["version"])
	}
	if code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/renew", `{"holder_type":"worker","holder_id":"other","ttl_seconds":300}`, nil); code != http.StatusConflict {
		t.Fatalf("wrong holder = %d %v", code, body)
	}
	if _, err := s.DB.ExecContext(ctx, "UPDATE tasks SET lease_until = ? WHERE id = ?", time.Date(2026, 11, 14, 11, 59, 0, 0, time.UTC), id); err != nil {
		t.Fatal(err)
	}
	if code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/renew", `{"holder_type":"worker","holder_id":"w1","ttl_seconds":300}`, nil); code != http.StatusConflict {
		t.Fatalf("expired renew = %d %v", code, body)
	}
}
