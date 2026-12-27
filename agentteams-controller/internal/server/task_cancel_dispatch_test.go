package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMainTaskCancelForRequest(t *testing.T) {
	h := &ProjectHandler{}
	reader := &stubTaskForgeReader{task: []byte(`{"task_kind":"main"}`)}
	h.SetTaskForgeReader(reader, "audience")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/cancel", nil)
	req.SetPathValue("id", "t1")
	if !mainTaskCancelForRequest(h, req) {
		t.Fatal("main task should use the controller cancellation fence")
	}
	reader.task = []byte(`{"task_kind":"execution"}`)
	if mainTaskCancelForRequest(h, req) {
		t.Fatal("execution task must stay on the service cancel route")
	}
	reader.task = []byte(`{"task_kind":"main"}`)
	reader.taskErr = errors.New("unavailable")
	if mainTaskCancelForRequest(h, req) {
		t.Fatal("unreadable task must fall back to the service route")
	}
	if mainTaskCancelForRequest(nil, req) {
		t.Fatal("nil project cannot dispatch")
	}
}
