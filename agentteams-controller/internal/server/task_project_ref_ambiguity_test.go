package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// conflictReader answers every project read with the service's typed 409
// ambiguous_project_ref (the same key lives in two addressable scopes).
func conflictReader() *stubTaskForgeReader {
	return &stubTaskForgeReader{projectErr: &taskforge.StatusError{StatusCode: http.StatusConflict, Path: "/internal/v1/projects/x", Body: `{"error":{"code":"ambiguous_project_ref"}}`}}
}

// TestResolveProjectUIDMapsConflictToAmbiguous pins that a service 409 is not
// flattened into "unknown ref": the controller carries a typed ambiguity so
// admission can answer 409 instead of guessing a project row.
func TestResolveProjectUIDMapsConflictToAmbiguous(t *testing.T) {
	h := &ProjectHandler{taskForgeReader: conflictReader(), taskForgeClaimsAudience: "agentteams-service"}
	_, err := h.resolveProjectUID(context.Background(), "mgr-req-20261213-235225")
	if !errors.Is(err, ErrProjectRefAmbiguous) {
		t.Fatalf("err = %v, want ErrProjectRefAmbiguous", err)
	}
}

// TestTaskExecutionAdmissionAmbiguousProjectRefIs409 pins the admission gate:
// an ambiguous project reference is a typed 409, never a 503 or a silent
// first-row match.
func TestTaskExecutionAdmissionAmbiguousProjectRefIs409(t *testing.T) {
	h := &ProjectHandler{taskForgeReader: conflictReader(), taskForgeClaimsAudience: "agentteams-service"}
	status, message := h.taskExecutionAdmissionFailure(context.Background(), "/teams/t/shared/tasks/tid/meta.json", map[string]any{
		"task_id":    "tid",
		"project_id": "mgr-req-20261213-235225",
	})
	if status != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (message %q)", status, message)
	}
	if !strings.Contains(message, "ambiguous") {
		t.Fatalf("message = %q, want an ambiguity explanation", message)
	}
}

// TestR1CreateTaskMetaRejectsAmbiguousProjectRef pins the protocol bridge: a
// service 409 on project resolution surfaces ErrProjectRefAmbiguous (mapped to
// HTTP 409), never ErrProjectRefUnresolved and never a task create.
func TestR1CreateTaskMetaRejectsAmbiguousProjectRef(t *testing.T) {
	rec := &r1ServiceRecorder{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/v1/projects/{ref}", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"code":"ambiguous_project_ref"}}`, http.StatusConflict)
	})
	mux.HandleFunc("POST /internal/v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		rec.lastBody = []byte("unexpected task create")
		fmt.Fprint(w, `{"id":"created","version":1}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cl, err := taskforge.NewClient(srv.URL, "test-secret")
	if err != nil {
		t.Fatalf("taskforge.NewClient: %v", err)
	}
	b := newR1TaskStateBackend(&R1Dependencies{Client: cl, Audience: "agentteams-service"}, newTaskStateMemoryStore())
	doc := []byte(`{"task_id":"t-9","title":"New","spec":"S","status":"planned","task_kind":"main","team_id":"team-y","project_id":"mgr-req-20261213-235225"}`)
	_, err = b.CreateTaskMeta(context.Background(), "teams/a/shared/tasks/t-9/meta.json", doc)
	if !errors.Is(err, ErrProjectRefAmbiguous) {
		t.Fatalf("err = %v, want ErrProjectRefAmbiguous", err)
	}
	if errors.Is(err, ErrProjectRefUnresolved) {
		t.Fatalf("ambiguous ref must not be reported as unresolved: %v", err)
	}
	if len(rec.lastBody) != 0 {
		t.Fatalf("no task create may run for an ambiguous project ref: %s", rec.lastBody)
	}
}
