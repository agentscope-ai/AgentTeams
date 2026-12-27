package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Opt in with an isolated, offline Worker fixture whose entrypoint waits for
// /run/start-login. This exercises the actual status command without OAuth.
func TestPrivateWorkerCardDocker(t *testing.T) {
	name, socket, image, container := os.Getenv("AT_LOGIN_TEST_ID"), os.Getenv("AT_LOGIN_TEST_SOCKET"), os.Getenv("AT_LOGIN_TEST_IMAGE"), os.Getenv("AT_LOGIN_TEST_CONTAINER")
	if name == "" || socket == "" || image == "" || container == "" {
		t.Skip("requires a delayed Docker login fixture")
	}
	d := backend.NewDockerBackend(backend.DockerConfig{SocketPath: socket, CodexWorkerImage: image}, "")
	s := testSecureInputs(t, &gatewayAssets{resources: &ResourceHandler{backend: backend.NewRegistry([]backend.WorkerBackend{d})}})
	worker := &v1.Worker{}
	worker.Name, worker.Namespace, worker.UID, worker.Spec.Runtime = name, "default", types.UID(name), "codex-chatgpt"
	if err := s.reader.(client.Client).Create(context.Background(), worker); err != nil {
		t.Fatal(err)
	}
	status := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/api/v1/native-status/chatgpt-worker/"+name, nil)
		req.SetPathValue("name", name)
		req.SetPathValue("provider", "chatgpt-worker")
		w := httptest.NewRecorder()
		s.nativeStatus(w, req.WithContext(context.WithValue(req.Context(), auth.CallerKeyForTest(), &siAdmin)))
		return w
	}
	if r := status(); r.Code != 503 || len(s.entries) != 0 {
		t.Fatalf("startup: %d", r.Code)
	}
	payload, _ := json.Marshal(map[string]string{"recipient": siAdmin.MatrixUserID, "provider": "chatgpt-worker", "name": name})
	req := httptest.NewRequest("POST", "/api/v1/secure-inputs?waitForLogin=true", bytes.NewReader(payload))
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), auth.CallerKeyForTest(), &siManager)))
	}()
	select {
	case <-done:
		t.Fatalf("premature response: %d", rec.Code)
	case <-time.After(1500 * time.Millisecond):
	}
	if err := exec.Command("docker", "exec", container, "touch", "/run/start-login").Run(); err != nil {
		t.Fatal(err)
	}
	<-done
	if r := status(); r.Code != 200 || !bytes.Contains(r.Body.Bytes(), []byte(`"authenticated":false`)) || len(s.entries) != 1 {
		t.Fatalf("web status: %d", r.Code)
	}
	var card secureInput
	if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &card) != nil || card.Recipient != siAdmin.MatrixUserID || card.Name != name || len(card.ID) != 32 {
		t.Fatalf("no bound card: %d", rec.Code)
	}
	if r := siCall(s, siAdmin, "POST", card.ID, "status", nil); r.Code != 200 || !bytes.Contains(r.Body.Bytes(), []byte(`"authenticated":false`)) {
		t.Fatalf("status: %d", r.Code)
	}
	if r := siCall(s, auth.CallerIdentity{Role: auth.RoleAdmin, MatrixUserID: "@other:test"}, "GET", card.ID, "", nil); r.Code == 200 {
		t.Fatal("recipient mismatch allowed")
	}
}
