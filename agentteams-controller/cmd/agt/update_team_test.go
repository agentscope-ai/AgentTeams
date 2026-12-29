package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUpdateTeamLeaderOnly(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if len(body) != 1 || body["leaderName"] != "dev" {
			t.Errorf("unexpected update: %v", body)
		}
		fmt.Fprint(w, `{"leaderName":"dev"}`)
	}))
	defer s.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", s.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "test")
	args := []string{"--name", "alpha", "--leader-name", "dev"}
	cmd := updateTeamCmd()
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	cmd = updateTeamCmd()
	cmd.SetArgs(append(args, "--workers", ""))
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected empty member list rejection")
	}
	if calls != 1 {
		t.Fatalf("got %d requests", calls)
	}
}
