package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAssistantArchiveCommand(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer manager-token" || r.URL.Path != "/api/v1/assistant/conversations" || r.URL.Query().Get("team") != "alpha" {
			t.Error("wrong caller or target")
		}
		switch r.Method {
		case "GET":
			if r.URL.Query().Get("view") != "archive" {
				t.Error("missing archive view")
			}
		case "PATCH":
			var body map[string]any
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["mainRoomId"] != "!main:test" || body["id"] != "abcdefghijklmnop" || body["archived"] != true {
				t.Error("invalid archive payload")
			}
		default:
			t.Error(r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("{}"))
	}))
	defer srv.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", srv.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "manager-token")
	for _, args := range [][]string{{"topics"}, {"archive", "!main:test", "abcdefghijklmnop"}} {
		cmd := newRootCommand("agt")
		cmd.SetArgs(append([]string{"assistant", "--team", "alpha"}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	}
}
