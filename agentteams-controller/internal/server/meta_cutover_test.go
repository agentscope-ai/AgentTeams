package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// Meta cutover: /tasks/{id}/meta serves the service row when the reader
// answers, and falls back to the legacy meta object on 404 or error.
// X-Workflow-Source reports the source.

type stubTaskForgeReader struct {
	task      []byte
	taskErr   error
	taskCalls int
	lastTask  string
}

func (s *stubTaskForgeReader) GetTaskMeta(_ context.Context, id string) ([]byte, error) {
	s.taskCalls++
	s.lastTask = id
	return s.task, s.taskErr
}

func u43TaskMetaReq(id string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+id+"/meta", nil)
	req.SetPathValue("id", id)
	return withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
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
	h := newTaskTestHandler(t, store, team("alpha-team"))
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
			h := newTaskTestHandler(t, store, team("alpha-team"))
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

// (no legacy OSS meta) must be served from the service row, not 404'd by
// the legacy resolver. The cutover branch therefore runs before the legacy
// resolution; the legacy access checks still apply on the fallback path.
func TestGetTaskMeta_ServiceOnlyTaskNoLegacyMeta(t *testing.T) {
	store := ossfake.NewMemory()
	svc := "\"task_id\":\"t1\",\"status\":\"running\",\"name\":\"service\""
	r := &stubTaskForgeReader{task: []byte(svc)}
	h := newTaskTestHandler(t, store, team("alpha-team"))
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
