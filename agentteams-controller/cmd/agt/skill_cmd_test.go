package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkillPublishUsesControllerAndMountedIdentity(t *testing.T) {
	archive := []byte("skill zip bytes")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/v1/skills" || r.Header.Get("Authorization") != "Bearer manager-token" {
			t.Errorf("incorrect publication route or identity: %s %s", r.Method, r.URL.Path)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		data, _ := io.ReadAll(file)
		if r.FormValue("scope") != "deployment" || !bytes.Equal(data, archive) {
			t.Error("publication must preserve the archive and use the deployment catalog")
		}
		_, _ = w.Write([]byte(`{"name":"travel-card","scope":"deployment","files":1,"scan":{"status":"pass"}}`))
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN", "")
	token := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(token, []byte("manager-token\n"), 0600)
	t.Setenv("AGENTTEAMS_AUTH_TOKEN_FILE", token)
	file := filepath.Join(t.TempDir(), "travel-card.zip")
	_ = os.WriteFile(file, archive, 0600)
	cmd := newRootCommand("agt")
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetArgs([]string{"skill", "publish", "-f", file})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `"scope": "deployment"`) {
		t.Fatal(output.String())
	}
}

func TestSkillPublishReportsControllerRejection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"skill scan blocked"}`, http.StatusUnprocessableEntity)
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	file := filepath.Join(t.TempDir(), "skill.zip")
	_ = os.WriteFile(file, []byte("zip"), 0600)
	cmd := newRootCommand("agt")
	cmd.SetArgs([]string{"skill", "publish", "-f", file})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "skill scan blocked") {
		t.Fatalf("expected rejection, got %v", err)
	}
}

func TestSkillListReadsDeploymentMetadata(t *testing.T) {
	const body = `{"skills":[{"name":"demo","source":"shared"}],"total":1}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RequestURI() != "/api/v1/skills" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		io.WriteString(w, body)
	}))
	defer server.Close()
	t.Setenv("AGENTTEAMS_CONTROLLER_URL", server.URL)
	cmd := newRootCommand("agt")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"skill", "list"})
	if err := cmd.Execute(); err != nil || strings.TrimSpace(out.String()) != body {
		t.Fatalf("list: %v %q", err, out.String())
	}
}

func TestSkillCommandRoleScope(t *testing.T) {
	for _, role := range []string{"", "manager", "admin", "worker", "remote-member", "remote_member", "team_leader", "leader", "human", "unknown"} {
		t.Run(role, func(t *testing.T) {
			t.Setenv("AGENTTEAMS_AGENT_ROLE", role)
			manage := role == "" || role == "manager" || role == "admin"
			read := manage || role == "team_leader" || role == "leader" || role == "human"
			for _, sub := range []string{"list", "install", "publish"} {
				cmd := newRootCommand("agt")
				cmd.SetOut(io.Discard)
				cmd.SetErr(io.Discard)
				args := []string{"skill", sub}
				if manage || read && sub == "list" {
					args = append(args, "--help")
				}
				cmd.SetArgs(args)
				err := cmd.Execute()
				if (err == nil) != (manage || read && sub == "list") {
					t.Errorf("skill %s: %v", sub, err)
				}
			}
			for _, verb := range []string{"create", "update"} {
				cmd, _, err := newRootCommand("agt").Find([]string{verb, "worker"})
				if err != nil || (cmd.Flags().Lookup("skills") != nil) != manage {
					t.Errorf("%s worker --skills: %v", verb, err)
				}
			}
		})
	}
}
