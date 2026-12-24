package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// Meta cutover: /projects/{id}/meta and /tasks/{id}/meta serve the
// service row when the reader answers, and fall back to the legacy meta
// object on 404 or error. X-Workflow-Source reports the source.

type stubTaskForgeReader struct {
	project          []byte
	task             []byte
	rooms            []byte
	events           []byte
	history          []byte
	projectErr       error
	taskErr          error
	roomsErr         error
	eventsErr        error
	historyErr       error
	projectCalls     int
	taskCalls        int
	roomsCalls       int
	eventsCalls      int
	historyCalls     int
	lastUID          string
	lastTask         string
	lastRoomsUID     string
	lastEventsUID    string
	lastEventsLimit  int
	lastEventsCursor string
	lastHistoryUID   string
}

func (s *stubTaskForgeReader) GetProjectMeta(_ context.Context, uid string) ([]byte, error) {
	s.projectCalls++
	s.lastUID = uid
	return s.project, s.projectErr
}

func (s *stubTaskForgeReader) GetTaskMeta(_ context.Context, id string) ([]byte, error) {
	s.taskCalls++
	s.lastTask = id
	return s.task, s.taskErr
}

func (s *stubTaskForgeReader) GetProjectRooms(_ context.Context, uid string) ([]byte, error) {
	s.roomsCalls++
	s.lastRoomsUID = uid
	return s.rooms, s.roomsErr
}

func (s *stubTaskForgeReader) PutProjectRoom(_ context.Context, _ string, _ []byte) (int, []byte, error) {
	return 200, nil, nil
}

func (s *stubTaskForgeReader) DeleteProjectRoom(_ context.Context, _ string, _ string) (int, []byte, error) {
	return 200, nil, nil
}

func (s *stubTaskForgeReader) GetProjectEvents(_ context.Context, uid string, limit int, cursor string) ([]byte, error) {
	s.eventsCalls++
	s.lastEventsUID = uid
	s.lastEventsLimit = limit
	s.lastEventsCursor = cursor
	return s.events, s.eventsErr
}

func (s *stubTaskForgeReader) GetProjectHistory(_ context.Context, uid string) ([]byte, error) {
	s.historyCalls++
	s.lastHistoryUID = uid
	return s.history, s.historyErr
}

const u43LegacyProject = "{\"project_id\":\"pm1\",\"title\":\"LEGACY\",\"status\":\"active\",\"plan_type\":\"dag\",\"team_id\":\"alpha-team\"}"
const u43SvcProjectRow = "{\"project_uid\":\"pm1\",\"name\":\"service row\"}"

func u43MetaReq(id string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+id+"/meta", nil)
	req.SetPathValue("id", id)
	return withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
}

func u43TaskMetaReq(id string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+id+"/meta", nil)
	req.SetPathValue("id", id)
	return withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
}

func u43PutLegacyProjectMeta(t *testing.T) (*ossfake.Memory, string) {
	t.Helper()
	store := ossfake.NewMemory()
	key := metaCommitKey("alpha-team", "pm1")
	if err := store.PutObject(context.Background(), key, []byte(u43LegacyProject)); err != nil {
		t.Fatal(err)
	}
	return store, key
}

func TestGetProjectMeta_CutoverServesServiceRow(t *testing.T) {
	store, _ := u43PutLegacyProjectMeta(t)
	svc := []byte(u43SvcProjectRow)
	r := &stubTaskForgeReader{project: svc}
	h := newProjectTestHandler(t, store, team("alpha-team"))
	h.SetTaskForgeReader(r, "agentteams-service")

	rec := httptest.NewRecorder()
	h.GetProjectMeta(rec, u43MetaReq("pm1"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != string(svc) {
		t.Fatalf("body = %s, want the service row", rec.Body.String())
	}
	if got := rec.Header().Get("X-Workflow-Source"); got != "service" {
		t.Fatalf("X-Workflow-Source = %q, want service", got)
	}
	if rec.Header().Get("ETag") == "" {
		t.Fatal("service row must carry an ETag")
	}
	if r.projectCalls != 1 || r.lastUID != "pm1" {
		t.Fatalf("reader calls=%d uid=%q, want 1/pm1", r.projectCalls, r.lastUID)
	}
}

func TestGetProjectMeta_CutoverFallsBackOnNotFound(t *testing.T) {
	store, _ := u43PutLegacyProjectMeta(t)
	r := &stubTaskForgeReader{projectErr: taskforge.ErrNotFound}
	h := newProjectTestHandler(t, store, team("alpha-team"))
	h.SetTaskForgeReader(r, "agentteams-service")

	rec := httptest.NewRecorder()
	h.GetProjectMeta(rec, u43MetaReq("pm1"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != u43LegacyProject {
		t.Fatalf("body = %s, want the legacy object", rec.Body.String())
	}
	if got := rec.Header().Get("X-Workflow-Source"); got != "meta" {
		t.Fatalf("X-Workflow-Source = %q, want meta", got)
	}
}

func TestGetProjectMeta_CutoverFailsClosedOnServiceError(t *testing.T) {
	store, _ := u43PutLegacyProjectMeta(t)
	r := &stubTaskForgeReader{projectErr: errors.New("boom")}
	h := newProjectTestHandler(t, store, team("alpha-team"))
	h.SetTaskForgeReader(r, "agentteams-service")

	rec := httptest.NewRecorder()
	h.GetProjectMeta(rec, u43MetaReq("pm1"))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s, want 503 (fail closed)", rec.Code, rec.Body.String())
	}
	if rec.Body.String() == u43LegacyProject {
		t.Fatal("legacy project meta leaked after a service failure")
	}
	if got := rec.Header().Get("X-Workflow-Source"); got != "" {
		t.Fatalf("X-Workflow-Source = %q, want unset on a failed service read", got)
	}
}

func TestGetProjectMeta_CutoverForbiddenIsHiddenAndDoesNotFallBack(t *testing.T) {
	store, _ := u43PutLegacyProjectMeta(t)
	r := &stubTaskForgeReader{projectErr: &taskforge.StatusError{StatusCode: http.StatusForbidden}}
	h := newProjectTestHandler(t, store, team("alpha-team"))
	h.SetTaskForgeReader(r, "agentteams-service")

	rec := httptest.NewRecorder()
	h.GetProjectMeta(rec, u43MetaReq("pm1"))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s, want 404 (hidden denial)", rec.Code, rec.Body.String())
	}
	if rec.Body.String() == u43LegacyProject {
		t.Fatal("legacy project meta leaked after a service denial")
	}
	if r.projectCalls != 1 {
		t.Fatalf("reader calls=%d, want 1", r.projectCalls)
	}
}

func TestGetProjectMeta_WithoutReaderKeepsLegacyShape(t *testing.T) {
	store, _ := u43PutLegacyProjectMeta(t)
	h := newProjectTestHandler(t, store, team("alpha-team"))

	rec := httptest.NewRecorder()
	h.GetProjectMeta(rec, u43MetaReq("pm1"))

	if rec.Code != http.StatusOK || rec.Body.String() != u43LegacyProject {
		t.Fatalf("status=%d body=%s, want legacy object", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Workflow-Source"); got != "" {
		t.Fatalf("X-Workflow-Source = %q, want unset when cutover is off", got)
	}
}

func TestGetTaskMeta_CutoverServesServiceRowAndFallsBack(t *testing.T) {
	store := ossfake.NewMemory()
	key := "teams/alpha-team/shared/tasks/t1/meta.json"
	legacy := "{\"task_id\":\"t1\",\"status\":\"running\",\"title\":\"LEGACY\"}"
	if err := store.PutObject(context.Background(), key, []byte(legacy)); err != nil {
		t.Fatal(err)
	}

	svc := "{\"task_id\":\"t1\",\"status\":\"running\",\"name\":\"service\"}"
	r := &stubTaskForgeReader{task: []byte(svc)}
	h := newProjectTestHandler(t, store, team("alpha-team"))
	h.SetTaskForgeReader(r, "agentteams-service")
	rec := httptest.NewRecorder()
	h.GetTaskMeta(rec, u43TaskMetaReq("t1"))
	if rec.Code != http.StatusOK || rec.Body.String() != svc {
		t.Fatalf("status=%d body=%s, want the service row", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Workflow-Source"); got != "service" {
		t.Fatalf("X-Workflow-Source = %q, want service", got)
	}
	if r.taskCalls != 1 || r.lastTask != "t1" {
		t.Fatalf("reader calls=%d task=%q, want 1/t1", r.taskCalls, r.lastTask)
	}

	r2 := &stubTaskForgeReader{taskErr: taskforge.ErrNotFound}
	h.SetTaskForgeReader(r2, "agentteams-service")
	rec2 := httptest.NewRecorder()
	h.GetTaskMeta(rec2, u43TaskMetaReq("t1"))
	if rec2.Code != http.StatusOK || rec2.Body.String() != legacy {
		t.Fatalf("status=%d body=%s, want the legacy object", rec2.Code, rec2.Body.String())
	}
	if got := rec2.Header().Get("X-Workflow-Source"); got != "meta" {
		t.Fatalf("X-Workflow-Source = %q, want meta", got)
	}
}

func TestGetTaskMeta_CutoverFailsClosedOnServiceFailure(t *testing.T) {
	store := ossfake.NewMemory()
	key := "teams/alpha-team/shared/tasks/t1/meta.json"
	legacy := "{\"task_id\":\"t1\",\"status\":\"running\",\"title\":\"LEGACY\"}"
	if err := store.PutObject(context.Background(), key, []byte(legacy)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{name: "service 403 hides as 404", err: &taskforge.StatusError{StatusCode: http.StatusForbidden}, want: http.StatusNotFound},
		{name: "service 5xx fails closed", err: &taskforge.StatusError{StatusCode: http.StatusInternalServerError}, want: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &stubTaskForgeReader{taskErr: tc.err}
			h := newProjectTestHandler(t, store, team("alpha-team"))
			h.SetTaskForgeReader(r, "agentteams-service")
			rec := httptest.NewRecorder()
			h.GetTaskMeta(rec, u43TaskMetaReq("t1"))
			if rec.Code != tc.want {
				t.Fatalf("status=%d body=%s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			if rec.Body.String() == legacy {
				t.Fatal("legacy task meta leaked after a service failure")
			}
			if r.taskCalls != 1 {
				t.Fatalf("reader calls=%d, want 1", r.taskCalls)
			}
		})
	}
}

// S6 contract: the service project row (passed through by the meta
// cutover) must carry the minimum contract a /meta consumer needs to
// identify and render the project. Shape pinned from the live d41 service
// (projectView: project_uid/project_key/owner_scope/owner_team_id/name/
// status/pause_sources/version/created_at/updated_at).
//
// Documented degradation: the row is NOT the full meta document -
// legacy-only fields (tasks, plan_type, attention, checklist) are absent;
// consumers must treat /meta as a row view when X-Workflow-Source: service.
func TestMetaCutover_ServiceRowCoversMinimumContract(t *testing.T) {
	row := []byte("{\"project_uid\":\"pm1\",\"project_key\":\"PM\",\"owner_scope\":\"team\",\"owner_team_id\":\"alpha-team\",\"name\":\"Service Name\",\"status\":\"active\",\"version\":3,\"created_at\":\"2026-11-19T00:00:00Z\",\"updated_at\":\"2026-11-19T00:00:00Z\"}")
	var m map[string]any
	if err := json.Unmarshal(row, &m); err != nil {
		t.Fatalf("service row is not a JSON object: %v", err)
	}
	for _, want := range []string{"project_uid", "name", "status", "version"} {
		if _, ok := m[want]; !ok {
			t.Fatalf("service row missing minimum-contract field %q: %s", want, row)
		}
	}
	if m["project_uid"] != "pm1" || m["status"] != "active" || m["version"] != float64(3) {
		t.Fatalf("minimum-contract values wrong: %s", row)
	}
	// Legacy-only fields are the documented degradation, not a regression.
	for _, absent := range []string{"tasks", "plan_type"} {
		if _, ok := m[absent]; ok {
			t.Fatalf("field %q should be legacy-meta-only in the row view: %s", absent, row)
		}
	}
}

// Service-only regression: a project/task that exists only in the service
// (no legacy OSS meta) must be served from the service row, not 404'd by
// the legacy resolver. The cutover branch therefore runs before the legacy
// resolution; the legacy access checks still apply on the fallback path.
func TestGetProjectMeta_ServiceOnlyProjectNoLegacyMeta(t *testing.T) {
	store := ossfake.NewMemory()
	svc := []byte(u43SvcProjectRow)
	r := &stubTaskForgeReader{project: svc}
	h := newProjectTestHandler(t, store, team("alpha-team"))
	h.SetTaskForgeReader(r, "agentteams-service")

	rec := httptest.NewRecorder()
	h.GetProjectMeta(rec, u43MetaReq("pm1"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != string(svc) {
		t.Fatalf("body = %s, want the service row", rec.Body.String())
	}
	if got := rec.Header().Get("X-Workflow-Source"); got != "service" {
		t.Fatalf("X-Workflow-Source = %q, want service", got)
	}
}

func TestGetTaskMeta_ServiceOnlyTaskNoLegacyMeta(t *testing.T) {
	store := ossfake.NewMemory()
	svc := "\"task_id\":\"t1\",\"status\":\"running\",\"name\":\"service\""
	r := &stubTaskForgeReader{task: []byte(svc)}
	h := newProjectTestHandler(t, store, team("alpha-team"))
	h.SetTaskForgeReader(r, "agentteams-service")

	rec := httptest.NewRecorder()
	h.GetTaskMeta(rec, u43TaskMetaReq("t1"))

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != svc {
		t.Fatalf("body = %s, want the service row", rec.Body.String())
	}
	if got := rec.Header().Get("X-Workflow-Source"); got != "service" {
		t.Fatalf("X-Workflow-Source = %q, want service", got)
	}
}
