package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCreateTeamRequiresAdmin(t *testing.T) {
	for _, name := range []string{"", "  ", "alice"} {
		t.Run("admin="+name, func(t *testing.T) {
			var payload struct{ Admin struct{ Name string } }
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				w.Write([]byte("{}"))
			}))
			defer srv.Close()
			t.Setenv("AGENTTEAMS_CONTROLLER_URL", srv.URL)
			cmd := createTeamCmd()
			args := []string{"--name", "alpha", "--leader-name", "lead"}
			if name != "" {
				args = append(args, "--admin", name)
			}
			cmd.SetArgs(args)
			err := cmd.Execute()
			if name == "alice" {
				if err != nil || payload.Admin.Name != name {
					t.Fatalf("admin = %q, err = %v", payload.Admin.Name, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "--admin is required") {
				t.Fatalf("missing admin: %v", err)
			}
		})
	}
}
