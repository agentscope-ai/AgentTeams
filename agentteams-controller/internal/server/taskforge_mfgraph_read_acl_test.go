package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

func TestMFGraphReadProjectACL(t *testing.T) {
	const upstreamOK = http.StatusOK
	newHandler := func(reader *humanACLReader, caller *authpkg.CallerIdentity, target string) (*httptest.ResponseRecorder, bool, *ProjectHandler) {
		t.Helper()
		h := newProjectTestHandler(t, ossfake.NewMemory())
		if reader != nil {
			h.SetTaskForgeReader(reader, "agentteams-service")
		}
		called := false
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(upstreamOK)
		})
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req = withCaller(req, caller)
		rec := httptest.NewRecorder()
		guardMFGraphProjectRead(h, next).ServeHTTP(rec, req)
		return rec, called, h
	}

	human := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha-team"}}
	t.Run("human project grant is checked before forwarding", func(t *testing.T) {
		reader := newHumanACLReader()
		rec, called, _ := newHandler(reader, human, "/api/v1/mfgraph/events?project_uid=p1")
		if rec.Code != upstreamOK || !called {
			t.Fatalf("status=%d called=%v body=%s", rec.Code, called, rec.Body.String())
		}
		if reader.projectCalls != 1 || !reader.projectClaimsOK || reader.projectClaims.ProjectUID != "p1" {
			t.Fatalf("project gate calls=%d claims=%+v", reader.projectCalls, reader.projectClaims)
		}
	})

	t.Run("hidden project is not forwarded", func(t *testing.T) {
		reader := newHumanACLReader()
		reader.projectErr = taskforge.ErrACLHidden
		rec, called, _ := newHandler(reader, human, "/api/v1/mfgraph/events?project_uid=p1")
		if rec.Code != http.StatusNotFound || called {
			t.Fatalf("status=%d called=%v body=%s", rec.Code, called, rec.Body.String())
		}
	})

	t.Run("admin keeps the project read bypass", func(t *testing.T) {
		reader := newHumanACLReader()
		reader.projectErr = taskforge.ErrACLHidden
		admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
		rec, called, _ := newHandler(reader, admin, "/api/v1/mfgraph/events?project_uid=p1")
		if rec.Code != upstreamOK || !called {
			t.Fatalf("status=%d called=%v body=%s", rec.Code, called, rec.Body.String())
		}
		if reader.projectCalls != 0 {
			t.Fatalf("admin project gate calls=%d, want 0", reader.projectCalls)
		}
	})

	t.Run("projects path gets the same ACL gate", func(t *testing.T) {
		reader := newHumanACLReader()
		rec, called, _ := newHandler(reader, human, "/api/v1/mfgraph/projects/p1/tree")
		if rec.Code != upstreamOK || !called {
			t.Fatalf("status=%d called=%v body=%s", rec.Code, called, rec.Body.String())
		}
		if reader.projectCalls != 1 || !reader.projectClaimsOK || reader.projectClaims.ProjectUID != "p1" {
			t.Fatalf("project gate calls=%d claims=%+v", reader.projectCalls, reader.projectClaims)
		}
	})

	t.Run("path and query project disagreement is rejected", func(t *testing.T) {
		reader := newHumanACLReader()
		rec, called, _ := newHandler(reader, human, "/api/v1/mfgraph/projects/p1/tree?project_uid=p2")
		if rec.Code != http.StatusBadRequest || called {
			t.Fatalf("status=%d called=%v body=%s", rec.Code, called, rec.Body.String())
		}
		if reader.projectCalls != 0 {
			t.Fatalf("conflicting request reached project gate %d times", reader.projectCalls)
		}
	})
}
