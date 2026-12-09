//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

// TestTeamProxyWriteThrough drives the R2-5a proxy against a real DB: the
// controller response is mirrored into res.teams/projection, and a controller
// delete records a tombstone that hides the row.
func TestTeamProxyWriteThrough(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, q := range []string{"DELETE FROM team_deletions", "DELETE FROM team_projections", "DELETE FROM teams"} {
		if _, err := h.res.ExecContext(ctx, q); err != nil {
			t.Fatalf("cleanup %q: %v", q, err)
		}
	}

	resp := resources.TeamResponse{
		Name: "proxy-team", TeamName: "Proxy Team", Phase: "Active",
		WorkerMembers: []resources.TeamWorkerRef{
			{Name: "leader", Role: "team_leader"},
			{Name: "w1", Role: "worker"},
		},
		LeaderName: "leader", WorkerNames: []string{"w1"}, ReadyWorkers: 1, TotalWorkers: 2,
	}
	body, _ := json.Marshal(resp)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost, r.Method == http.MethodPut:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer controller.Close()

	proxy := &resources.TeamProxy{Store: h.store, ControllerURL: controller.URL}

	post := httptest.NewRequest(http.MethodPost, "/api/v1/teams", strings.NewReader(`{"name":"proxy-team"}`))
	rec := httptest.NewRecorder()
	proxy.CreateHTTP().ServeHTTP(rec, post)
	if rec.Code != http.StatusOK || rec.Body.String() != string(body) {
		t.Fatalf("create = %d %q", rec.Code, rec.Body.String())
	}
	got, err := h.store.GetTeam(ctx, "proxy-team")
	if err != nil {
		t.Fatalf("get after create: %v", err)
	}
	if !reflect.DeepEqual(got.Response(), resp) {
		t.Fatalf("stored response = %+v, want %+v", got.Response(), resp)
	}
	if len(got.TeamUID) != 26 {
		t.Fatalf("team_uid = %q", got.TeamUID)
	}

	resp.TeamName = "Proxy Team 2"
	body, _ = json.Marshal(resp)
	put := httptest.NewRequest(http.MethodPut, "/api/v1/teams/proxy-team", strings.NewReader("{}"))
	put.SetPathValue("name", "proxy-team")
	rec = httptest.NewRecorder()
	proxy.UpdateHTTP().ServeHTTP(rec, put)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d %s", rec.Code, rec.Body.String())
	}
	got, err = h.store.GetTeam(ctx, "proxy-team")
	if err != nil || got.Response().TeamName != "Proxy Team 2" {
		t.Fatalf("get after update = %+v err=%v", got, err)
	}

	del := httptest.NewRequest(http.MethodDelete, "/api/v1/teams/proxy-team", nil)
	del.SetPathValue("name", "proxy-team")
	rec = httptest.NewRecorder()
	proxy.DeleteHTTP().ServeHTTP(rec, del)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d", rec.Code)
	}
	if _, err := h.store.GetTeam(ctx, "proxy-team"); !errors.Is(err, resources.ErrNotFound) {
		t.Fatalf("deleted team err = %v, want ErrNotFound", err)
	}
	if n := h.count(t, "team_deletions"); n != 1 {
		t.Fatalf("tombstones = %d, want 1", n)
	}
}
