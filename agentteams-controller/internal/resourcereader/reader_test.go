package resourcereader

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

func TestTypedGetAndList(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/v1/resources/teams/t1", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"apiVersion":"agentteams.io/v1beta1","kind":"Team","metadata":{"name":"t1"},"spec":{"admin":{"name":"alice"}}}`))
	})
	mux.HandleFunc("/internal/v1/resources/teams", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"items":[{"apiVersion":"agentteams.io/v1beta1","kind":"Team","metadata":{"name":"t1"},"spec":{"admin":{"name":"alice"}}}]}`))
	})
	mux.HandleFunc("/internal/v1/resources/workers/missing", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	r := New(srv.URL, "tok")
	if !r.Configured() {
		t.Fatal("expected configured")
	}
	var team v1beta1.Team
	found, err := r.GetTeam(context.Background(), "t1", &team)
	if err != nil || !found || team.Name != "t1" || team.Spec.Admin.Name != "alice" {
		t.Fatalf("GetTeam = %+v found=%v err=%v", team, found, err)
	}
	var list v1beta1.TeamList
	if err := r.ListTeams(context.Background(), &list); err != nil || len(list.Items) != 1 {
		t.Fatalf("ListTeams err=%v items=%v", err, list.Items)
	}
	var w v1beta1.Worker
	found, err = r.GetWorker(context.Background(), "missing", &w)
	if err != nil || found {
		t.Fatalf("GetWorker missing found=%v err=%v", found, err)
	}
	if New("", "").Configured() || New("http://x", "").Configured() {
		t.Fatal("empty URL/token must be unconfigured")
	}
}
