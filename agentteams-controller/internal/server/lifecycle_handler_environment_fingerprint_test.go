package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestLifecycleReadyPersistsEnvironmentFingerprint(t *testing.T) {
	scheme := newLifecycleTestScheme(t)
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "alpha-dev", Namespace: "default"},
		Status:     v1beta1.WorkerStatus{Phase: "Running"},
	}
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1beta1.Worker{}).
		WithObjects(worker).
		Build()
	backendStub := &stubWorkerBackend{status: backend.StatusRunning}
	handler := NewLifecycleHandler(k8sClient, backend.NewRegistry([]backend.WorkerBackend{backendStub}), "default")

	payload := `{"lastActiveAt":"2026-09-14T10:00:00Z","environmentFingerprint":{"runtime":" qwenpaw ","container_image_sha":"sha256:abc","bundle_version":"0.1.1-alpha.3","sidecar_url":"http://matrix:6167","unexpected":"drop"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/workers/alpha-dev/ready", strings.NewReader(payload))
	req.SetPathValue("name", "alpha-dev")
	rec := httptest.NewRecorder()

	handler.Ready(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected status %d, got %d: %s", http.StatusNoContent, rec.Code, rec.Body.String())
	}

	var updated v1beta1.Worker
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: "alpha-dev", Namespace: "default"}, &updated); err != nil {
		t.Fatalf("get worker: %v", err)
	}
	want := map[string]string{
		"runtime":             "qwenpaw",
		"container_image_sha": "sha256:abc",
		"bundle_version":      "0.1.1-alpha.3",
		"sidecar_url":         "http://matrix:6167",
	}
	if !sameStringMap(updated.Status.EnvironmentFingerprint, want) {
		t.Fatalf("environmentFingerprint = %#v, want %#v", updated.Status.EnvironmentFingerprint, want)
	}

	resp := workerToResponse(&updated)
	if !sameStringMap(resp.EnvironmentFingerprint, want) {
		t.Fatalf("response fingerprint = %#v, want %#v", resp.EnvironmentFingerprint, want)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	if !strings.Contains(string(raw), `"environmentFingerprint"`) {
		t.Fatalf("response JSON missing environmentFingerprint: %s", raw)
	}
}

func TestNormalizeEnvironmentFingerprint(t *testing.T) {
	if got := normalizeEnvironmentFingerprint(nil); got != nil {
		t.Fatalf("nil input = %#v, want nil", got)
	}
	if got := normalizeEnvironmentFingerprint(map[string]string{"unexpected": "x", "runtime": "   "}); got != nil {
		t.Fatalf("unknown/empty input = %#v, want nil", got)
	}
	long := strings.Repeat("x", 300)
	got := normalizeEnvironmentFingerprint(map[string]string{"runtime": " qwenpaw ", "container_image_sha": long, "extra": "ignored"})
	if got["runtime"] != "qwenpaw" {
		t.Fatalf("trimmed runtime = %q", got["runtime"])
	}
	if len(got["container_image_sha"]) != maxEnvironmentFingerprintValueLen {
		t.Fatalf("truncated length = %d, want %d", len(got["container_image_sha"]), maxEnvironmentFingerprintValueLen)
	}
	if _, ok := got["extra"]; ok {
		t.Fatalf("unknown key kept: %#v", got)
	}
}
