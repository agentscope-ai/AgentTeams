package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// roleACLReader captures the claims of the service calls made by the
// non-admin project-read gate. The embedded stub returns the configured
// payloads/errors and keeps the project/task call counters.
type roleACLReader struct {
	*stubTaskForgeReader
	projectClaims []taskforge.Claims
	taskClaims    []taskforge.Claims
	historyClaims []taskforge.Claims
	eventsClaims  []taskforge.Claims
}

func newRoleACLReader() *roleACLReader {
	return &roleACLReader{stubTaskForgeReader: &stubTaskForgeReader{
		project: []byte(`{"project_uid":"p1","project_key":"p1","owner_team_id":"alpha-team"}`),
		task:    []byte(`{"id":"t1","project_uid":"p1","assignee_type":"worker","assignee_id":"worker-cr","title":"Task One","status":"in_progress"}`),
		taskErr: taskforge.ErrACLHidden,
		history: []byte(`{"project_uid":"p1","snapshots":[],"count":0}`),
		events:  []byte(`{"project_uid":"p1","events":[]}`),
	}}
}

func captureClaims(dst *[]taskforge.Claims, ctx context.Context) {
	if claims, ok := taskforge.ClaimsFromContext(ctx); ok {
		*dst = append(*dst, claims)
	}
}

func (r *roleACLReader) GetProjectMeta(ctx context.Context, uid string) ([]byte, error) {
	captureClaims(&r.projectClaims, ctx)
	return r.stubTaskForgeReader.GetProjectMeta(ctx, uid)
}

func (r *roleACLReader) GetTaskMeta(ctx context.Context, id string) ([]byte, error) {
	captureClaims(&r.taskClaims, ctx)
	return r.stubTaskForgeReader.GetTaskMeta(ctx, id)
}

func (r *roleACLReader) GetProjectHistory(ctx context.Context, uid string) ([]byte, error) {
	captureClaims(&r.historyClaims, ctx)
	return r.stubTaskForgeReader.GetProjectHistory(ctx, uid)
}

func (r *roleACLReader) GetProjectEvents(ctx context.Context, uid string, limit int, cursor string) ([]byte, error) {
	captureClaims(&r.eventsClaims, ctx)
	return r.stubTaskForgeReader.GetProjectEvents(ctx, uid, limit, cursor)
}

func roleReadCaller(role string) *authpkg.CallerIdentity {
	switch role {
	case authpkg.RoleManager:
		return &authpkg.CallerIdentity{Role: role, Username: "ops-manager"}
	case authpkg.RoleTeamLeader:
		return &authpkg.CallerIdentity{Role: role, Username: "alpha-lead", WorkerName: "alpha-lead", Team: "alpha-team"}
	case authpkg.RoleWorker:
		return &authpkg.CallerIdentity{Role: role, Username: "worker-cr", WorkerName: "worker-cr", Team: "alpha-team"}
	default:
		return &authpkg.CallerIdentity{Role: role, Username: "someone"}
	}
}

func roleACLRequest(method, target string, caller *authpkg.CallerIdentity, values map[string]string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	for key, value := range values {
		req.SetPathValue(key, value)
	}
	return withCaller(req, caller)
}

type roleReadRoute struct {
	name          string
	allowedStatus int
	handler       func(t *testing.T) *ProjectHandler
	run           func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder
}

func roleReadRoutes() []roleReadRoute {
	generic := func(t *testing.T) *ProjectHandler {
		return newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
	}
	spawnHandler := func(t *testing.T) *ProjectHandler {
		h, _ := spawnMsgEnv(t, makeHistoryDBBytes(t, []historyRow{{
			kind: "context_msg", role: "user", content: "task", sessionID: "sub-3f2a9b1c",
		}}))
		return h
	}
	return []roleReadRoute{
		{
			name: "signal-events", allowedStatus: http.StatusOK, handler: generic,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetProjectSignalEvents(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/signal-events", caller, map[string]string{"id": "p1"}))
				return rec
			},
		},
		{
			name: "attention", allowedStatus: http.StatusOK, handler: generic,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetProjectAttention(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/attention", caller, map[string]string{"id": "p1"}))
				return rec
			},
		},
		{
			name: "task inspection", allowedStatus: http.StatusOK, handler: generic,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetTaskInspection(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/tasks/t1", caller, map[string]string{"id": "p1", "taskId": "t1"}))
				return rec
			},
		},
		{
			// No Langfuse configuration is installed in the fake handler;
			// reaching that configuration read (503) proves the gate allowed.
			name: "task traces", allowedStatus: http.StatusServiceUnavailable, handler: generic,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetTaskTraces(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/tasks/t1/traces", caller, map[string]string{"id": "p1", "taskId": "t1"}))
				return rec
			},
		},
		{
			name: "task artifact", allowedStatus: http.StatusOK, handler: generic,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetTaskArtifact(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/tasks/t1/artifact", caller, map[string]string{"id": "p1", "taskId": "t1"}))
				return rec
			},
		},
		{
			name: "spawns", allowedStatus: http.StatusOK, handler: generic,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetProjectSpawns(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/spawns", caller, map[string]string{"id": "p1"}))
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
			name: "history snapshot", allowedStatus: http.StatusOK, handler: generic,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetProjectHistorySnapshot(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/history/1723785123456789010", caller, map[string]string{"id": "p1", "timestamp": "1723785123456789010"}))
				return rec
			},
		},
		{
			name: "control_action events", allowedStatus: http.StatusOK, handler: generic,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetProjectEvents(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/events?kind=control_action", caller, map[string]string{"id": "p1"}))
				return rec
			},
		},
	}
}

func TestLegacyProjectReadGateRolesAllowed(t *testing.T) {
	for _, route := range roleReadRoutes() {
		for _, role := range []string{authpkg.RoleManager, authpkg.RoleTeamLeader, authpkg.RoleWorker} {
			t.Run(route.name+"/"+role, func(t *testing.T) {
				h := route.handler(t)
				reader := newRoleACLReader()
				h.SetTaskForgeReader(reader, "agentteams-service")
				caller := roleReadCaller(role)
				rec := route.run(h, caller)
				if rec.Code != route.allowedStatus {
					t.Fatalf("status=%d, want %d; body=%s", rec.Code, route.allowedStatus, rec.Body.String())
				}
				if reader.projectCalls != 1 {
					t.Fatalf("project ACL reads=%d, want 1", reader.projectCalls)
				}
				if len(reader.projectClaims) != 1 {
					t.Fatalf("project claims captured=%d, want 1", len(reader.projectClaims))
				}
				claims := reader.projectClaims[0]
				wantType := taskforge.ActorManager
				wantID := "ops-manager"
				wantTeam := ""
				switch role {
				case authpkg.RoleTeamLeader:
					wantType, wantID, wantTeam = taskforge.ActorLeader, "alpha-lead", "alpha-team"
				case authpkg.RoleWorker:
					wantType, wantID, wantTeam = taskforge.ActorWorker, "worker-cr", "alpha-team"
				}
				if claims.ActorType != wantType || claims.ActorID != wantID || claims.TeamID != wantTeam ||
					claims.Audience != "agentteams-service" {
					t.Fatalf("claims=%+v, want %s/%s/team=%q/audience", claims, wantType, wantID, wantTeam)
				}
			})
		}
	}
}

func TestLegacyProjectReadGateRolesDeniedByServiceACL(t *testing.T) {
	for _, route := range roleReadRoutes() {
		for _, role := range []string{authpkg.RoleManager, authpkg.RoleTeamLeader, authpkg.RoleWorker} {
			for _, gateErr := range []struct {
				name string
				err  error
			}{
				{name: "ACL hidden", err: taskforge.ErrACLHidden},
				{name: "plain 404", err: taskforge.ErrNotFound},
			} {
				t.Run(route.name+"/"+role+"/"+gateErr.name, func(t *testing.T) {
					h := route.handler(t)
					reader := newRoleACLReader()
					reader.projectErr = gateErr.err
					// For worker task routes this keeps the D11 task read
					// hidden as well; project-level routes never call it.
					reader.taskErr = taskforge.ErrACLHidden
					h.SetTaskForgeReader(reader, "agentteams-service")
					caller := roleReadCaller(role)
					rec := route.run(h, caller)
					if rec.Code != http.StatusNotFound {
						t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
					}
					if reader.projectCalls != 1 {
						t.Fatalf("project ACL reads=%d, want 1", reader.projectCalls)
					}
					body := rec.Body.String()
					for _, leaked := range []string{"Task One", "Proceed?", "legacy-snapshot", "sub-3f2a9b1c"} {
						if strings.Contains(body, leaked) {
							t.Fatalf("legacy data %q leaked after ACL denial: %s", leaked, body)
						}
					}
				})
			}
		}
	}
}

func TestLegacyProjectReadGateErrorKindsFailClosed(t *testing.T) {
	roles := []string{authpkg.RoleManager, authpkg.RoleTeamLeader, authpkg.RoleWorker}
	cases := []struct {
		name   string
		reader func() *roleACLReader
		nilRdr bool
	}{
		{name: "missing reader", nilRdr: true},
		{name: "ACL hidden", reader: func() *roleACLReader {
			r := newRoleACLReader()
			r.projectErr = taskforge.ErrACLHidden
			return r
		}},
		{name: "plain 404", reader: func() *roleACLReader {
			r := newRoleACLReader()
			r.projectErr = taskforge.ErrNotFound
			return r
		}},
		{name: "forbidden 403", reader: func() *roleACLReader {
			r := newRoleACLReader()
			r.projectErr = &taskforge.StatusError{StatusCode: http.StatusForbidden}
			return r
		}},
		{name: "server error", reader: func() *roleACLReader {
			r := newRoleACLReader()
			r.projectErr = &taskforge.StatusError{StatusCode: http.StatusInternalServerError}
			return r
		}},
		{name: "transport error", reader: func() *roleACLReader {
			r := newRoleACLReader()
			r.projectErr = errors.New("service transport failed")
			return r
		}},
	}
	for _, role := range roles {
		for _, tc := range cases {
			t.Run(role+"/"+tc.name, func(t *testing.T) {
				h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
				var reader *roleACLReader
				if !tc.nilRdr {
					reader = tc.reader()
					h.SetTaskForgeReader(reader, "agentteams-service")
				}
				rec := httptest.NewRecorder()
				h.GetProjectAttention(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/attention", roleReadCaller(role), map[string]string{"id": "p1"}))
				if rec.Code != http.StatusNotFound {
					t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
				}
				if reader != nil && reader.projectCalls != 1 {
					t.Fatalf("project ACL reads=%d, want 1", reader.projectCalls)
				}
				if strings.Contains(rec.Body.String(), "Proceed?") {
					t.Fatalf("attention data leaked on failure: %s", rec.Body.String())
				}
			})
		}
	}
}

func TestLegacyProjectReadWorkerD11SelfRead(t *testing.T) {
	caller := roleReadCaller(authpkg.RoleWorker)
	taskPayloads := []struct {
		name string
		task map[string]any
	}{
		{name: "created", task: map[string]any{"id": "t1", "project_uid": "p1", "creator_type": "worker", "creator_id": "worker-cr"}},
		{name: "assigned", task: map[string]any{"id": "t1", "project_uid": "p1", "assignee_type": "worker", "assignee_id": "worker-cr"}},
		{name: "leased", task: map[string]any{"id": "t1", "project_uid": "p1", "lease_holder_type": "worker", "lease_holder_id": "worker-cr"}},
		{name: "untyped assignee", task: map[string]any{"id": "t1", "project_uid": "p1", "assignee_id": "worker-cr"}},
	}
	routes := []struct {
		name          string
		allowedStatus int
		run           func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder
	}{
		{
			name: "task inspection", allowedStatus: http.StatusOK,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetTaskInspection(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/tasks/t1", caller, map[string]string{"id": "p1", "taskId": "t1"}))
				return rec
			},
		},
		{
			name: "task artifact", allowedStatus: http.StatusOK,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetTaskArtifact(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/tasks/t1/artifact", caller, map[string]string{"id": "p1", "taskId": "t1"}))
				return rec
			},
		},
		{
			name: "task traces", allowedStatus: http.StatusServiceUnavailable,
			run: func(h *ProjectHandler, caller *authpkg.CallerIdentity) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetTaskTraces(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/tasks/t1/traces", caller, map[string]string{"id": "p1", "taskId": "t1"}))
				return rec
			},
		},
	}
	for _, payload := range taskPayloads {
		for _, route := range routes {
			for _, projectErr := range []error{taskforge.ErrACLHidden, taskforge.ErrNotFound} {
				name := route.name + "/" + payload.name
				if errors.Is(projectErr, taskforge.ErrNotFound) {
					name += "/plain project 404"
				}
				t.Run(name, func(t *testing.T) {
					h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
					reader := newRoleACLReader()
					reader.projectErr = projectErr
					reader.taskErr = nil
					raw, err := json.Marshal(payload.task)
					if err != nil {
						t.Fatal(err)
					}
					reader.task = raw
					h.SetTaskForgeReader(reader, "agentteams-service")
					rec := route.run(h, caller)
					if rec.Code != route.allowedStatus {
						t.Fatalf("status=%d, want %d; body=%s", rec.Code, route.allowedStatus, rec.Body.String())
					}
					if reader.projectCalls != 1 {
						t.Fatalf("project ACL reads=%d, want 1", reader.projectCalls)
					}
					if reader.taskCalls != 1 {
						t.Fatalf("task self-read checks=%d, want 1", reader.taskCalls)
					}
					if len(reader.taskClaims) != 1 {
						t.Fatalf("task claims captured=%d, want 1", len(reader.taskClaims))
					}
					claims := reader.taskClaims[0]
					if claims.ActorType != taskforge.ActorWorker || claims.ActorID != "worker-cr" ||
						claims.TeamID != "alpha-team" || claims.Audience != "agentteams-service" {
						t.Fatalf("task claims=%+v, want real worker claims", claims)
					}
				})
			}
		}
	}
}

func TestLegacyProjectReadWorkerD11RejectsUnrelatedTasks(t *testing.T) {
	caller := roleReadCaller(authpkg.RoleWorker)
	runInspection := func(h *ProjectHandler) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.GetTaskInspection(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/tasks/t1", caller, map[string]string{"id": "p1", "taskId": "t1"}))
		return rec
	}
	selfTask := map[string]any{"id": "t1", "project_uid": "p1", "assignee_type": "worker", "assignee_id": "worker-cr"}
	cases := []struct {
		name         string
		projectErr   error
		taskErr      error
		task         map[string]any
		wantTaskCall int
	}{
		{
			name: "service task read hidden", projectErr: taskforge.ErrACLHidden,
			taskErr: taskforge.ErrACLHidden, wantTaskCall: 1,
		},
		{
			name: "assigned to another worker", projectErr: taskforge.ErrACLHidden,
			task: map[string]any{"id": "t1", "project_uid": "p1", "assignee_type": "worker", "assignee_id": "other-worker"}, wantTaskCall: 1,
		},
		{
			name: "creator type mismatch", projectErr: taskforge.ErrACLHidden,
			task: map[string]any{"id": "t1", "project_uid": "p1", "creator_type": "human", "creator_id": "worker-cr"}, wantTaskCall: 1,
		},
		{
			name: "task belongs to another project", projectErr: taskforge.ErrACLHidden,
			task: map[string]any{"id": "t1", "project_uid": "p2", "assignee_type": "worker", "assignee_id": "worker-cr"}, wantTaskCall: 1,
		},
		{
			name: "task id mismatch", projectErr: taskforge.ErrACLHidden,
			task: map[string]any{"id": "t2", "project_uid": "p1", "assignee_type": "worker", "assignee_id": "worker-cr"}, wantTaskCall: 1,
		},
		{
			name: "task read transport failure", projectErr: taskforge.ErrACLHidden,
			taskErr: errors.New("service transport failed"), task: selfTask, wantTaskCall: 1,
		},
		{
			name: "project forbidden never self reads", projectErr: &taskforge.StatusError{StatusCode: http.StatusForbidden},
			task: selfTask, wantTaskCall: 0,
		},
		{
			name: "project transport failure never self reads", projectErr: errors.New("service transport failed"),
			task: selfTask, wantTaskCall: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
			reader := newRoleACLReader()
			reader.projectErr = tc.projectErr
			reader.taskErr = tc.taskErr
			if tc.task != nil {
				raw, err := json.Marshal(tc.task)
				if err != nil {
					t.Fatal(err)
				}
				reader.task = raw
			}
			h.SetTaskForgeReader(reader, "agentteams-service")
			rec := runInspection(h)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
			}
			if reader.taskCalls != tc.wantTaskCall {
				t.Fatalf("task self-read checks=%d, want %d", reader.taskCalls, tc.wantTaskCall)
			}
			if strings.Contains(rec.Body.String(), "Task One") {
				t.Fatalf("task data leaked: %s", rec.Body.String())
			}
		})
	}
}

func TestLegacyProjectReadWorkerProjectLevelStaysHiddenWithoutGrant(t *testing.T) {
	caller := roleReadCaller(authpkg.RoleWorker)
	selfTask := []byte(`{"id":"t1","project_uid":"p1","assignee_type":"worker","assignee_id":"worker-cr"}`)
	cases := []struct {
		name string
		run  func(h *ProjectHandler) *httptest.ResponseRecorder
	}{
		{
			name: "attention",
			run: func(h *ProjectHandler) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetProjectAttention(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/attention", caller, map[string]string{"id": "p1"}))
				return rec
			},
		},
		{
			name: "signal-events",
			run: func(h *ProjectHandler) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetProjectSignalEvents(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/signal-events", caller, map[string]string{"id": "p1"}))
				return rec
			},
		},
		{
			name: "spawns",
			run: func(h *ProjectHandler) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetProjectSpawns(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/spawns", caller, map[string]string{"id": "p1"}))
				return rec
			},
		},
		{
			name: "history",
			run: func(h *ProjectHandler) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetProjectHistory(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/history", caller, map[string]string{"id": "p1"}))
				return rec
			},
		},
		{
			name: "events",
			run: func(h *ProjectHandler) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.GetProjectEvents(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/events", caller, map[string]string{"id": "p1"}))
				return rec
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
			reader := newRoleACLReader()
			reader.projectErr = taskforge.ErrACLHidden
			reader.historyErr = taskforge.ErrACLHidden
			reader.eventsErr = taskforge.ErrACLHidden
			reader.taskErr = nil
			reader.task = selfTask
			h.SetTaskForgeReader(reader, "agentteams-service")
			rec := tc.run(h)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
			}
			if reader.taskCalls != 0 {
				t.Fatalf("project-level route performed %d task self-reads", reader.taskCalls)
			}
			for _, leaked := range []string{"Task One", "Proceed?", "legacy-snapshot"} {
				if strings.Contains(rec.Body.String(), leaked) {
					t.Fatalf("project data %q leaked: %s", leaked, rec.Body.String())
				}
			}
		})
	}
}

func TestLegacyProjectReadSignalEventsReusesServiceProjectDocument(t *testing.T) {
	for _, role := range []string{authpkg.RoleManager, authpkg.RoleTeamLeader, authpkg.RoleWorker} {
		t.Run(role, func(t *testing.T) {
			h := newProjectTestHandler(t, ossfake.NewMemory(), team("alpha-team"))
			reader := newRoleACLReader()
			reader.project = []byte(`{"project_uid":"p1","name":"Service Project","team_id":"alpha-team"}`)
			reader.events = []byte(`{"project_uid":"p1","events":[]}`)
			h.SetTaskForgeReader(reader, "agentteams-service")
			rec := httptest.NewRecorder()
			h.GetProjectSignalEvents(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/signal-events", roleReadCaller(role), map[string]string{"id": "p1"}))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if reader.projectCalls != 1 {
				t.Fatalf("project ACL reads=%d, want 1 (no system-claim project re-read)", reader.projectCalls)
			}
			if len(reader.projectClaims) != 1 || reader.projectClaims[0].ActorType == taskforge.ActorSystem {
				t.Fatalf("project claims=%+v, want the caller's real claims only", reader.projectClaims)
			}
			if reader.eventsCalls != 1 {
				t.Fatalf("event feed reads=%d, want 1", reader.eventsCalls)
			}
		})
	}
}

func TestLegacyProjectHistoryGateNonAdminRoles(t *testing.T) {
	for _, role := range []string{authpkg.RoleManager, authpkg.RoleTeamLeader, authpkg.RoleWorker} {
		t.Run(role+"/allowed", func(t *testing.T) {
			h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
			reader := newRoleACLReader()
			h.SetTaskForgeReader(reader, "agentteams-service")
			rec := httptest.NewRecorder()
			h.GetProjectHistory(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/history", roleReadCaller(role), map[string]string{"id": "p1"}))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("X-Project-History-Source"); got != "service" {
				t.Fatalf("history source=%q, want service", got)
			}
			if reader.projectCalls != 0 || reader.historyCalls != 1 {
				t.Fatalf("project reads=%d history reads=%d, want 0/1", reader.projectCalls, reader.historyCalls)
			}
			if len(reader.historyClaims) != 1 || reader.historyClaims[0].ActorType == taskforge.ActorSystem {
				t.Fatalf("history claims=%+v, want the caller's real claims", reader.historyClaims)
			}
		})
		for _, gateErr := range []struct {
			name string
			err  error
		}{
			{name: "ACL hidden", err: taskforge.ErrACLHidden},
			{name: "plain 404", err: taskforge.ErrNotFound},
			{name: "transport error", err: errors.New("service transport failed")},
		} {
			t.Run(role+"/"+gateErr.name, func(t *testing.T) {
				h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
				reader := newRoleACLReader()
				reader.historyErr = gateErr.err
				h.SetTaskForgeReader(reader, "agentteams-service")
				rec := httptest.NewRecorder()
				h.GetProjectHistory(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/history", roleReadCaller(role), map[string]string{"id": "p1"}))
				if rec.Code != http.StatusNotFound {
					t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), "1723785123456789010") {
					t.Fatalf("legacy history leaked: %s", rec.Body.String())
				}
				if reader.historyCalls != 1 {
					t.Fatalf("history reads=%d, want 1", reader.historyCalls)
				}
			})
		}
		t.Run(role+"/missing reader", func(t *testing.T) {
			h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
			rec := httptest.NewRecorder()
			h.GetProjectHistory(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/history", roleReadCaller(role), map[string]string{"id": "p1"}))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
			}
		})
	}
	t.Run("admin plain service 404 keeps legacy fallback", func(t *testing.T) {
		h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
		reader := newRoleACLReader()
		reader.historyErr = taskforge.ErrNotFound
		h.SetTaskForgeReader(reader, "agentteams-service")
		rec := httptest.NewRecorder()
		h.GetProjectHistory(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/history",
			&authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}, map[string]string{"id": "p1"}))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "1723785123456789010") {
			t.Fatalf("status=%d body=%s, want legacy snapshot fallback for admin", rec.Code, rec.Body.String())
		}
	})
}

func TestLegacyProjectEventsGateNonAdminRoles(t *testing.T) {
	for _, role := range []string{authpkg.RoleManager, authpkg.RoleTeamLeader, authpkg.RoleWorker} {
		t.Run(role+"/allowed", func(t *testing.T) {
			h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
			reader := newRoleACLReader()
			reader.events = []byte(`{"project_uid":"p1","events":[{"ts":"2026-12-15T00:00:00Z","task_id":"t1","action":"svc-action"}]}`)
			h.SetTaskForgeReader(reader, "agentteams-service")
			rec := httptest.NewRecorder()
			h.GetProjectEvents(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/events", roleReadCaller(role), map[string]string{"id": "p1"}))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("X-Workflow-Source"); got != "service" {
				t.Fatalf("events source=%q, want service", got)
			}
			if reader.eventsCalls != 1 || len(reader.eventsClaims) != 1 ||
				reader.eventsClaims[0].ActorType == taskforge.ActorSystem {
				t.Fatalf("event reads=%d claims=%+v, want one real-claim service read", reader.eventsCalls, reader.eventsClaims)
			}
		})
		for _, gateErr := range []struct {
			name string
			err  error
		}{
			{name: "ACL hidden", err: taskforge.ErrACLHidden},
			{name: "plain 404", err: taskforge.ErrNotFound},
			{name: "transport error", err: errors.New("service transport failed")},
		} {
			t.Run(role+"/"+gateErr.name, func(t *testing.T) {
				h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
				reader := newRoleACLReader()
				reader.eventsErr = gateErr.err
				h.SetTaskForgeReader(reader, "agentteams-service")
				rec := httptest.NewRecorder()
				h.GetProjectEvents(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/events", roleReadCaller(role), map[string]string{"id": "p1"}))
				if rec.Code != http.StatusNotFound {
					t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), "delegate_task") {
					t.Fatalf("legacy event feed leaked: %s", rec.Body.String())
				}
				if reader.eventsCalls != 1 {
					t.Fatalf("event reads=%d, want 1", reader.eventsCalls)
				}
			})
		}
		t.Run(role+"/missing reader", func(t *testing.T) {
			h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"))
			rec := httptest.NewRecorder()
			h.GetProjectEvents(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/events", roleReadCaller(role), map[string]string{"id": "p1"}))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status=%d, want 404; body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestLegacyProjectReadDirectAndTeamGrantsAllowed(t *testing.T) {
	cases := []struct {
		name     string
		caller   *authpkg.CallerIdentity
		wantType taskforge.ActorType
	}{
		{
			name: "manager direct grant", wantType: taskforge.ActorManager,
			caller: &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "ops-manager"},
		},
		{
			name: "team leader grant outside legacy project team", wantType: taskforge.ActorLeader,
			caller: &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "beta-lead", Team: "beta-team"},
		},
		{
			name: "worker grant outside legacy project team", wantType: taskforge.ActorWorker,
			caller: &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "worker-cr", WorkerName: "worker-cr", Team: "beta-team"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newProjectTestHandler(t, seedHumanReadFixture(t), team("alpha-team"), team("beta-team"))
			reader := newRoleACLReader()
			h.SetTaskForgeReader(reader, "agentteams-service")
			rec := httptest.NewRecorder()
			h.GetProjectAttention(rec, roleACLRequest(http.MethodGet, "/api/v1/projects/p1/attention", tc.caller, map[string]string{"id": "p1"}))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d, want 200; body=%s", rec.Code, rec.Body.String())
			}
			if len(reader.projectClaims) != 1 || reader.projectClaims[0].ActorType != tc.wantType {
				t.Fatalf("claims=%+v, want actor type %s", reader.projectClaims, tc.wantType)
			}
		})
	}
}
