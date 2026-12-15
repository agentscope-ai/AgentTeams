package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// humanACLReader wraps the shared read stub to capture the claims of the
// service calls made by the human ACL gate and the service-gated history /
// events handlers.
type humanACLReader struct {
	*stubTaskForgeReader
	projectClaims   taskforge.Claims
	projectClaimsOK bool
	historyClaims   taskforge.Claims
	historyClaimsOK bool
	eventsClaims    taskforge.Claims
	eventsClaimsOK  bool
}

func newHumanACLReader() *humanACLReader {
	return &humanACLReader{stubTaskForgeReader: &stubTaskForgeReader{
		project: []byte(`{"project_uid":"p1","project_key":"p1","owner_team_id":"alpha-team"}`),
		history: []byte(`{"project_id":"p1","snapshots":[{"snapshot_id":"svc-1","created_at":"2026-12-15T00:00:00Z"}]}`),
		events:  []byte(`{"project_id":"p1","events":[{"ts":"2026-12-15T00:00:00Z","task_id":"t1","action":"svc-action"}]}`),
	}}
}

func (r *humanACLReader) GetProjectMeta(ctx context.Context, uid string) ([]byte, error) {
	if claims, ok := taskforge.ClaimsFromContext(ctx); ok {
		r.projectClaims = claims
		r.projectClaimsOK = true
	}
	return r.stubTaskForgeReader.GetProjectMeta(ctx, uid)
}

func (r *humanACLReader) GetProjectHistory(ctx context.Context, uid string) ([]byte, error) {
	if claims, ok := taskforge.ClaimsFromContext(ctx); ok {
		r.historyClaims = claims
		r.historyClaimsOK = true
	}
	return r.stubTaskForgeReader.GetProjectHistory(ctx, uid)
}

func (r *humanACLReader) GetProjectEvents(ctx context.Context, uid string, limit int, cursor string) ([]byte, error) {
	if claims, ok := taskforge.ClaimsFromContext(ctx); ok {
		r.eventsClaims = claims
		r.eventsClaimsOK = true
	}
	return r.stubTaskForgeReader.GetProjectEvents(ctx, uid, limit, cursor)
}

func seedHumanReadFixture(t *testing.T) *ossfake.Memory {
	t.Helper()
	store := ossfake.NewMemory()
	putProject(store, "teams/alpha-team/shared/projects/p1/meta.json", map[string]any{
		"project_id": "p1", "title": "Alpha", "status": "active",
		"plan_type": "dag", "team_id": "alpha-team",
		"tasks": []map[string]any{
			{"task_id": "t1", "title": "Task One", "status": "in_progress"},
		},
	})
	putTaskMeta(store, "alpha-team", "t1", map[string]any{
		"project_id": "p1", "room_id": "!room:server", "status": "in_progress",
		"result_path": "shared/tasks/t1/result.md",
		"attention": []map[string]any{{
			"kind": "approval", "question": "Proceed?", "attempt": 1,
			"requestedAt": "2026-12-15T00:00:00Z", "resolved": false,
		}},
		"history": []map[string]any{{
			"ts": "2026-12-15T00:00:00Z", "from": "planned", "to": "assigned",
			"action": "delegate_task", "actor": "leader:alpha",
		}},
	})
	if err := store.PutObject(context.Background(), "teams/alpha-team/shared/tasks/t1/result.md", []byte("artifact")); err != nil {
		t.Fatalf("seed artifact: %v", err)
	}
	putHistorySnapshot(store, "teams/alpha-team/shared/projects/p1/", "1723785123456789010", `{"project_id":"p1","status":"active","updated_by":"legacy-snapshot"}`)
	return store
}

func TestHumanProjectReadGateClaimsAndRoles(t *testing.T) {
	t.Run("human claims mirror the gateway", func(t *testing.T) {
		h := newProjectTestHandler(t, ossfake.NewMemory())
		reader := newHumanACLReader()
		h.SetTaskForgeReader(reader, "agentteams-service")
		caller := &authpkg.CallerIdentity{
			Role:                 authpkg.RoleHuman,
			Username:             "alice",
			Teams:                []string{"alpha-team", "beta-team"},
			HumanPermissionLevel: 2,
		}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/attention", nil)
		req.Header.Set("X-Request-Id", "req-1")
		req.Header.Set("X-Trace-Id", "trace-1")

		if _, err := h.serviceHumanProjectRead(req, caller, "p1"); err != nil {
			t.Fatalf("serviceHumanProjectRead: %v", err)
		}
		if reader.projectCalls != 1 {
			t.Fatalf("project reads=%d, want 1", reader.projectCalls)
		}
		if !reader.projectClaimsOK {
			t.Fatal("service project read carried no claims")
		}
		got := reader.projectClaims
		if got.ActorType != taskforge.ActorHuman || got.ActorID != "alice" ||
			got.TeamID != "alpha-team,beta-team" || !got.Human ||
			got.Audience != "agentteams-service" || got.RequestID != "req-1" || got.TraceID != "trace-1" {
			t.Fatalf("human claims=%+v, want human/alice/multi-team/audience/request ids", got)
		}
	})

	t.Run("username falls back to Matrix identity", func(t *testing.T) {
		h := newProjectTestHandler(t, ossfake.NewMemory())
		reader := newHumanACLReader()
		h.SetTaskForgeReader(reader, "agentteams-service")
		caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, MatrixUserID: "@alice:matrix.local"}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/attention", nil)
		if _, err := h.serviceHumanProjectRead(req, caller, "p1"); err != nil {
			t.Fatalf("serviceHumanProjectRead: %v", err)
		}
		if got := reader.projectClaims.ActorID; got != "@alice:matrix.local" {
			t.Fatalf("actor=%q, want Matrix fallback", got)
		}
	})

	t.Run("non-human roles keep existing behavior and skip the service", func(t *testing.T) {
		for _, role := range []string{authpkg.RoleAdmin, authpkg.RoleManager, authpkg.RoleTeamLeader, authpkg.RoleWorker} {
			t.Run(role, func(t *testing.T) {
				h := newProjectTestHandler(t, ossfake.NewMemory())
				reader := newHumanACLReader()
				reader.projectErr = taskforge.ErrACLHidden
				h.SetTaskForgeReader(reader, "agentteams-service")
				req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/attention", nil)
				rec := httptest.NewRecorder()
				caller := &authpkg.CallerIdentity{Role: role, Username: "someone", Team: "alpha-team"}
				if !h.authorizeHumanProjectRead(rec, req, caller, "p1") {
					t.Fatalf("role %s was gated by the human helper", role)
				}
				if reader.projectCalls != 0 {
					t.Fatalf("role %s called the human project gate %d times", role, reader.projectCalls)
				}
			})
		}
	})
}

func TestHumanProjectReadGateFailsClosed(t *testing.T) {
	cases := []struct {
		name   string
		reader func() *humanACLReader
		nilRdr bool
	}{
		{name: "missing reader", nilRdr: true},
		{name: "acl hidden", reader: func() *humanACLReader {
			r := newHumanACLReader()
			r.projectErr = taskforge.ErrACLHidden
			return r
		}},
		{name: "plain 404", reader: func() *humanACLReader {
			r := newHumanACLReader()
			r.projectErr = taskforge.ErrNotFound
			return r
		}},
		{name: "forbidden", reader: func() *humanACLReader {
			r := newHumanACLReader()
			r.projectErr = &taskforge.StatusError{StatusCode: http.StatusForbidden}
			return r
		}},
		{name: "server error", reader: func() *humanACLReader {
			r := newHumanACLReader()
			r.projectErr = &taskforge.StatusError{StatusCode: http.StatusInternalServerError}
			return r
		}},
		{name: "transport error", reader: func() *humanACLReader {
			r := newHumanACLReader()
			r.projectErr = errors.New("service transport failed")
			return r
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newProjectTestHandler(t, ossfake.NewMemory())
			if !tc.nilRdr {
				h.SetTaskForgeReader(tc.reader(), "agentteams-service")
			}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/attention", nil)
			rec := httptest.NewRecorder()
			caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha-team"}}
			if h.authorizeHumanProjectRead(rec, req, caller, "p1") {
				t.Fatal("human read was allowed")
			}
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status=%d, want hidden 404; body=%s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "internal") {
				t.Fatalf("hidden response leaked an internal error: %s", rec.Body.String())
			}
		})
	}
}

func TestLegacyProjectReadRoutesHumanACL(t *testing.T) {
	genericHandler := func(t *testing.T) *ProjectHandler {
		return newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
	}
	spawnHandler := func(t *testing.T) *ProjectHandler {
		h, _ := spawnMsgEnv(t, makeHistoryDBBytes(t, []historyRow{{
			kind: "context_msg", role: "user", content: "task", sessionID: "sub-3f2a9b1c",
		}}))
		return h
	}
	withPath := func(method, path, key, value string, caller *authpkg.CallerIdentity) *http.Request {
		req := httptest.NewRequest(method, path, nil)
		req.SetPathValue(key, value)
		return withCaller(req, caller)
	}
	cases := []struct {
		name          string
		allowedStatus int
		handler       func(t *testing.T) *ProjectHandler
		run           func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder
	}{
		{
			name: "signal-events", allowedStatus: http.StatusOK, handler: genericHandler,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				req := withPath(http.MethodGet, "/api/v1/projects/p1/signal-events", "id", "p1", caller)
				rec := httptest.NewRecorder()
				h.GetProjectSignalEvents(rec, req)
				return rec
			},
		},
		{
			name: "attention", allowedStatus: http.StatusOK, handler: genericHandler,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				req := withPath(http.MethodGet, "/api/v1/projects/p1/attention", "id", "p1", caller)
				rec := httptest.NewRecorder()
				h.GetProjectAttention(rec, req)
				return rec
			},
		},
		{
			name: "task inspection", allowedStatus: http.StatusOK, handler: genericHandler,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				req := withPath(http.MethodGet, "/api/v1/projects/p1/tasks/t1", "id", "p1", caller)
				req.SetPathValue("taskId", "t1")
				rec := httptest.NewRecorder()
				h.GetTaskInspection(rec, req)
				return rec
			},
		},
		{
			// No Langfuse configuration is installed in the fake handler;
			// reaching that configuration read (503) proves the ACL gate
			// allowed the human through.
			name: "task traces", allowedStatus: http.StatusServiceUnavailable, handler: genericHandler,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				req := withPath(http.MethodGet, "/api/v1/projects/p1/tasks/t1/traces", "id", "p1", caller)
				req.SetPathValue("taskId", "t1")
				rec := httptest.NewRecorder()
				h.GetTaskTraces(rec, req)
				return rec
			},
		},
		{
			name: "task artifact", allowedStatus: http.StatusOK, handler: genericHandler,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				req := withPath(http.MethodGet, "/api/v1/projects/p1/tasks/t1/artifact", "id", "p1", caller)
				req.SetPathValue("taskId", "t1")
				rec := httptest.NewRecorder()
				h.GetTaskArtifact(rec, req)
				return rec
			},
		},
		{
			name: "spawns", allowedStatus: http.StatusOK, handler: genericHandler,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				req := withPath(http.MethodGet, "/api/v1/projects/p1/spawns", "id", "p1", caller)
				rec := httptest.NewRecorder()
				h.GetProjectSpawns(rec, req)
				return rec
			},
		},
		{
			name: "spawn messages", allowedStatus: http.StatusOK, handler: spawnHandler,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				return spawnMessagesRequest(h, caller, "p1", "sub-3f2a9b1c", "")
			},
		},
		{
			name: "history snapshot", allowedStatus: http.StatusOK, handler: genericHandler,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				req := withPath(http.MethodGet, "/api/v1/projects/p1/history/1723785123456789010", "id", "p1", caller)
				req.SetPathValue("timestamp", "1723785123456789010")
				rec := httptest.NewRecorder()
				h.GetProjectHistorySnapshot(rec, req)
				return rec
			},
		},
		{
			name: "control_action events", allowedStatus: http.StatusOK, handler: genericHandler,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				req := withPath(http.MethodGet, "/api/v1/projects/p1/events?kind=control_action", "id", "p1", caller)
				rec := httptest.NewRecorder()
				h.GetProjectEvents(rec, req)
				return rec
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("direct human ACL member outside team allowed", func(t *testing.T) {
				h := tc.handler(t)
				reader := newHumanACLReader()
				h.SetTaskForgeReader(reader, "agentteams-service")
				caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"beta-team"}}
				rec := tc.run(h, caller)
				if rec.Code != tc.allowedStatus {
					t.Fatalf("status=%d, want %d; body=%s", rec.Code, tc.allowedStatus, rec.Body.String())
				}
				if reader.projectCalls != 1 {
					t.Fatalf("project ACL reads=%d, want 1", reader.projectCalls)
				}
			})
			for _, gateErr := range []struct {
				name string
				err  error
			}{
				{name: "ACL hidden", err: taskforge.ErrACLHidden},
				{name: "plain 404", err: taskforge.ErrNotFound},
			} {
				t.Run("ungranted team member hidden via "+gateErr.name, func(t *testing.T) {
					h := tc.handler(t)
					reader := newHumanACLReader()
					reader.projectErr = gateErr.err
					h.SetTaskForgeReader(reader, "agentteams-service")
					caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha-team"}}
					rec := tc.run(h, caller)
					if rec.Code != http.StatusNotFound {
						t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
					}
					if reader.projectCalls != 1 {
						t.Fatalf("project ACL reads=%d, want 1", reader.projectCalls)
					}
					if strings.Contains(rec.Body.String(), "delegate_task") ||
						strings.Contains(rec.Body.String(), "legacy-snapshot") {
						t.Fatalf("legacy project data leaked for ungranted human: %s", rec.Body.String())
					}
				})
			}
			t.Run("missing service reader fails closed", func(t *testing.T) {
				h := tc.handler(t)
				h.SetTaskForgeReader(nil, "agentteams-service")
				caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha-team"}}
				rec := tc.run(h, caller)
				if rec.Code != http.StatusNotFound {
					t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
				}
			})
		})
	}
}

func TestHumanHistoryAndEventsUseServiceACLWithoutLegacyFallback(t *testing.T) {
	t.Run("history direct ACL member served by service", func(t *testing.T) {
		h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
		reader := newHumanACLReader()
		h.SetTaskForgeReader(reader, "agentteams-service")
		caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"beta-team"}}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/history", nil)
		req.SetPathValue("id", "p1")
		req = withCaller(req, caller)
		rec := httptest.NewRecorder()
		h.GetProjectHistory(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Project-History-Source"); got != "service" {
			t.Fatalf("history source=%q, want service", got)
		}
		if !strings.Contains(rec.Body.String(), "svc-1") || strings.Contains(rec.Body.String(), "legacy-snapshot") {
			t.Fatalf("history body=%s, want service snapshots only", rec.Body.String())
		}
		if reader.projectCalls != 0 || reader.historyCalls != 1 {
			t.Fatalf("project reads=%d history reads=%d, want 0/1 (no duplicate ACL call)", reader.projectCalls, reader.historyCalls)
		}
		if !reader.historyClaimsOK || reader.historyClaims.ActorID != "alice" || reader.historyClaims.TeamID != "beta-team" {
			t.Fatalf("history claims=%+v, want real human claims", reader.historyClaims)
		}
	})

	t.Run("events direct ACL member served by service", func(t *testing.T) {
		h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
		reader := newHumanACLReader()
		h.SetTaskForgeReader(reader, "agentteams-service")
		caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"beta-team"}}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/events", nil)
		req.SetPathValue("id", "p1")
		req = withCaller(req, caller)
		rec := httptest.NewRecorder()
		h.GetProjectEvents(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-Workflow-Source"); got != "service" {
			t.Fatalf("events source=%q, want service", got)
		}
		if !strings.Contains(rec.Body.String(), "svc-action") || strings.Contains(rec.Body.String(), "delegate_task") {
			t.Fatalf("events body=%s, want service feed only", rec.Body.String())
		}
		if reader.projectCalls != 0 || reader.eventsCalls != 1 {
			t.Fatalf("project reads=%d event reads=%d, want 0/1 (no duplicate ACL call)", reader.projectCalls, reader.eventsCalls)
		}
		if !reader.eventsClaimsOK || reader.eventsClaims.ActorID != "alice" || reader.eventsClaims.TeamID != "beta-team" {
			t.Fatalf("events claims=%+v, want real human claims", reader.eventsClaims)
		}
	})

	for _, tc := range []struct {
		name string
		call func(h *ProjectHandler, w http.ResponseWriter, r *http.Request)
	}{
		{name: "history", call: func(h *ProjectHandler, w http.ResponseWriter, r *http.Request) { h.GetProjectHistory(w, r) }},
		{name: "events", call: func(h *ProjectHandler, w http.ResponseWriter, r *http.Request) { h.GetProjectEvents(w, r) }},
	} {
		for _, gateErr := range []struct {
			name string
			err  error
		}{
			{name: "ACL hidden", err: taskforge.ErrACLHidden},
			{name: "plain 404", err: taskforge.ErrNotFound},
			{name: "server error", err: &taskforge.StatusError{StatusCode: http.StatusInternalServerError}},
		} {
			t.Run(tc.name+"/"+gateErr.name+" hidden without legacy fallback", func(t *testing.T) {
				h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
				reader := newHumanACLReader()
				if tc.name == "history" {
					reader.historyErr = gateErr.err
				} else {
					reader.eventsErr = gateErr.err
				}
				h.SetTaskForgeReader(reader, "agentteams-service")
				caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha-team"}}
				req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/"+tc.name, nil)
				req.SetPathValue("id", "p1")
				req = withCaller(req, caller)
				rec := httptest.NewRecorder()
				tc.call(h, rec, req)
				if rec.Code != http.StatusNotFound {
					t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), "delegate_task") ||
					strings.Contains(rec.Body.String(), "legacy-snapshot") {
					t.Fatalf("legacy data leaked after service refusal: %s", rec.Body.String())
				}
			})
		}
		t.Run(tc.name+"/missing reader hidden", func(t *testing.T) {
			h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
			caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"alpha-team"}}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/"+tc.name, nil)
			req.SetPathValue("id", "p1")
			req = withCaller(req, caller)
			rec := httptest.NewRecorder()
			tc.call(h, rec, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestHumanReadChecksProjectBeforeTaskAndRoomScope(t *testing.T) {
	t.Run("task must belong to the authorized project", func(t *testing.T) {
		h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
		reader := newHumanACLReader()
		h.SetTaskForgeReader(reader, "agentteams-service")
		caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"beta-team"}}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/tasks/t-other", nil)
		req.SetPathValue("id", "p1")
		req.SetPathValue("taskId", "t-other")
		req = withCaller(req, caller)
		rec := httptest.NewRecorder()
		h.GetTaskInspection(rec, req)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "task not found") {
			t.Fatalf("status=%d body=%s, want task-not-found after project ACL", rec.Code, rec.Body.String())
		}
		if reader.projectCalls != 1 {
			t.Fatalf("project ACL reads=%d, want 1", reader.projectCalls)
		}
	})

	t.Run("spawn session must resolve to the authorized project", func(t *testing.T) {
		h, store := spawnMsgEnv(t, makeHistoryDBBytes(t, []historyRow{{
			kind: "context_msg", role: "user", content: "task", sessionID: "sub-3f2a9b1c",
		}}))
		putChats(store, "alpha-lead", []map[string]any{
			spawnChat("sub-3f2a9b1c", map[string]any{"spawn": true, "root_session_id": "matrix:!room:server"}),
			spawnChat("sub-other", map[string]any{"spawn": true, "root_session_id": "matrix:!elsewhere:server"}),
		})
		reader := newHumanACLReader()
		h.SetTaskForgeReader(reader, "agentteams-service")
		caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "alice", Teams: []string{"beta-team"}}
		rec := spawnMessagesRequest(h, caller, "p1", "sub-other", "")
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "spawn session not found") {
			t.Fatalf("status=%d body=%s, want spawn-not-in-project after project ACL", rec.Code, rec.Body.String())
		}
		if reader.projectCalls != 1 {
			t.Fatalf("project ACL reads=%d, want 1", reader.projectCalls)
		}
	})
}

func TestLegacyProjectReadNonHumanBehaviorUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name string
		role string
	}{
		{name: "admin", role: authpkg.RoleAdmin},
		{name: "manager", role: authpkg.RoleManager},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
			reader := newHumanACLReader()
			reader.projectErr = taskforge.ErrACLHidden
			h.SetTaskForgeReader(reader, "agentteams-service")
			caller := &authpkg.CallerIdentity{Role: tc.role, Username: "operator"}
			req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/attention", nil)
			req.SetPathValue("id", "p1")
			req = withCaller(req, caller)
			rec := httptest.NewRecorder()
			h.GetProjectAttention(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if reader.projectCalls != 0 {
				t.Fatalf("non-human read called the human service gate %d times", reader.projectCalls)
			}
		})
	}

	t.Run("team leader keeps legacy team scope", func(t *testing.T) {
		h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
		reader := newHumanACLReader()
		h.SetTaskForgeReader(reader, "agentteams-service")
		caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "leader", Team: "beta-team"}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/attention", nil)
		req.SetPathValue("id", "p1")
		req = withCaller(req, caller)
		rec := httptest.NewRecorder()
		h.GetProjectAttention(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status=%d, want 404 for cross-team team leader; body=%s", rec.Code, rec.Body.String())
		}
		if reader.projectCalls != 0 {
			t.Fatalf("team leader called the human service gate %d times", reader.projectCalls)
		}
	})
}
