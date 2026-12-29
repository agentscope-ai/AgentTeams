package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReservedWorkerIdentity(t *testing.T) {
	h := &ResourceHandler{}
	for _, body := range []string{`{"name":"default"}`, `{"name":"alice","workerName":"manager"}`} {
		r := httptest.NewRequest(http.MethodPost, "/workers", strings.NewReader(body))
		w := httptest.NewRecorder()
		h.CreateWorker(w, r)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "reserved") {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	r := httptest.NewRequest(http.MethodPut, "/workers/alice", strings.NewReader(`{"workerName":"default"}`))
	r.SetPathValue("name", "alice")
	w := httptest.NewRecorder()
	h.UpdateWorker(w, r)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "reserved") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}
