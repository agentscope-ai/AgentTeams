package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// UpdateWorker is the other worker (re)creation entry point: a CR update
// makes the reconciler re-create the container, so the durable reme-memory
// wiring must be refreshed before it starts (same guarantee as CreateWorker).
func TestUpdateWorkerReplaysReMeWiring(t *testing.T) {
	svc := &replayService{agent: &ReMeAgentView{
		AgentID: "dsh-dev", Endpoint: "/internal/v1/reme/dsh-dev",
		AuthToken: "tok-upsert", Status: "running", Version: 1,
	}}
	base := httptest.NewServer(svc.handler())
	defer base.Close()
	svc.setURL(base.URL)
	store := ossfake.NewMemory()

	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "dsh-dev", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Model: "qwen3.5-plus", Runtime: "deepseek-harness"},
	}
	scheme := newServerTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(worker).Build()
	handler := NewResourceHandler(k8sClient, "default", nil, "", nil)
	handler.remeReplayer = newReplayer(svc, store, false)

	body := []byte(`{"image":"agentteams/agentteams-harness-deepseek:dsh030rc2-reme-20261217"}`)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/workers/dsh-dev", bytes.NewReader(body))
	req.SetPathValue("name", "dsh-dev")
	rec := httptest.NewRecorder()
	handler.UpdateWorker(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("UpdateWorker status = %d: %s", rec.Code, rec.Body.String())
	}

	entries := readPatchEntries(t, store, "dsh-dev")
	if len(entries) != 1 || entries[0]["id"] != "reme-memory" {
		t.Fatalf("profile-patch entries = %v", entries)
	}
	cfg := entries[0]["config"].(map[string]any)
	if cfg["endpoint"] != base.URL+"/internal/v1/reme/dsh-dev" {
		t.Errorf("endpoint = %v", cfg["endpoint"])
	}
	if cfg["authToken"] != "tok-upsert" {
		t.Errorf("authToken = %v", cfg["authToken"])
	}
}

// A worker on another runtime gets no ReMe wiring from the update path.
func TestUpdateWorkerSkipsReMeWiringForOtherRuntime(t *testing.T) {
	svc := &replayService{agent: &ReMeAgentView{
		AgentID: "qp-dev", Endpoint: "/internal/v1/reme/qp-dev",
		AuthToken: "tok-qp", Status: "running", Version: 1,
	}}
	base := httptest.NewServer(svc.handler())
	defer base.Close()
	svc.setURL(base.URL)
	store := ossfake.NewMemory()

	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "qp-dev", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{Model: "qwen3.5-plus", Runtime: "qwenpaw"},
	}
	scheme := newServerTestScheme(t)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(worker).Build()
	handler := NewResourceHandler(k8sClient, "default", nil, "", nil)
	handler.remeReplayer = newReplayer(svc, store, false)

	body := []byte(`{"image":"agentteams/agentteams-harness-qwenpaw:v1.2.7"}`)
	req := httptest.NewRequest(http.MethodPut, "/api/v1/workers/qp-dev", bytes.NewReader(body))
	req.SetPathValue("name", "qp-dev")
	rec := httptest.NewRecorder()
	handler.UpdateWorker(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("UpdateWorker status = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := store.GetObject(t.Context(), "agents/qp-dev/runtime/dsh/profile-patch.yml"); err == nil {
		t.Fatal("non-DSH worker must not get a DSH profile-patch object")
	}
}
