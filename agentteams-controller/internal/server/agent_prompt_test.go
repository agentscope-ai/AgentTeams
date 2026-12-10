package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type promptFixtureTokens map[string]authpkg.CallerIdentity

func (tokens promptFixtureTokens) Authenticate(_ context.Context, token string) (*authpkg.CallerIdentity, error) {
	identity, ok := tokens[token]
	if !ok {
		return nil, errors.New("invalid fixture token")
	}
	return &identity, nil
}

func newPromptFixture(t *testing.T, store oss.StorageClient) http.Handler {
	t.Helper()
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: "default", Annotations: map[string]string{v1beta1.AnnotationPromptSource: v1beta1.PromptSourceWorkspace}}
	}
	worker := &v1beta1.Worker{ObjectMeta: meta("prompt-worker"), Spec: v1beta1.WorkerSpec{WorkerName: "prompt-runtime", Runtime: "codex", Model: "fixture"}}
	leader := &v1beta1.Worker{ObjectMeta: meta("prompt-leader"), Spec: v1beta1.WorkerSpec{Runtime: "codex"}}
	legacy := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: "default"}}
	manager := &v1beta1.Manager{ObjectMeta: meta("default"), Spec: v1beta1.ManagerSpec{Runtime: "codex"}}
	team := &v1beta1.Team{ObjectMeta: meta("prompt-team"), Spec: v1beta1.TeamSpec{AllowLeaderPromptEdit: true,
		WorkerMembers: []v1beta1.TeamWorkerRef{{Name: leader.Name, Role: "team_leader"}, {Name: worker.Name, Role: "worker"}}}}
	human := &v1beta1.Human{ObjectMeta: meta("editor"), Spec: v1beta1.HumanSpec{PermissionLevel: 2, AccessibleTeams: []string{team.Name}, WorkspaceFileAccess: "readwrite"},
		Status: v1beta1.HumanStatus{MatrixUserID: "@editor:local"}}
	viewer := &v1beta1.Human{ObjectMeta: meta("viewer"), Spec: v1beta1.HumanSpec{PermissionLevel: 2, AccessibleTeams: []string{team.Name}},
		Status: v1beta1.HumanStatus{MatrixUserID: "@viewer:local"}}
	api := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(worker, leader, legacy, manager, team, human, viewer).Build()
	seeds := map[string]string{"prompt-runtime": "Initial worker instructions", "prompt-leader": "Initial leader instructions", "manager": "Initial manager instructions"}
	for name, content := range seeds {
		if err := store.PutObject(t.Context(), "agents/"+name+"/AGENTS.md", []byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	tokens := promptFixtureTokens{
		"fixture-admin":         {Role: authpkg.RoleAdmin, Username: "admin", ServiceAccountNamespace: "default"},
		"fixture-manager":       {Role: authpkg.RoleManager, Username: "manager", ServiceAccountNamespace: "default"},
		"fixture-worker":        {Role: authpkg.RoleWorker, Username: worker.Name, ServiceAccountNamespace: "default"},
		"fixture-leader":        {Role: authpkg.RoleTeamLeader, Username: leader.Name, Team: team.Name, ServiceAccountNamespace: "default"},
		"fixture-other-manager": {Role: authpkg.RoleManager, Username: "manager", ServiceAccountNamespace: "other"},
		"fixture-other-worker":  {Role: authpkg.RoleWorker, Username: worker.Name, ServiceAccountNamespace: "other"},
	}
	authentication := authpkg.NewCompositeAuthenticator(tokens,
		authpkg.NewMatrixTokenAuthenticator(api, "default", &staticWhoami{validToken: "fixture-human", userID: human.Status.MatrixUserID}),
		authpkg.NewMatrixTokenAuthenticator(api, "default", &staticWhoami{validToken: "fixture-viewer", userID: viewer.Status.MatrixUserID}),
	)
	mw := authpkg.NewMiddleware(authentication, nil, authpkg.NewAuthorizer(), api, "default")
	return NewHTTPServer(":0", ServerDeps{Client: api, APIReader: api, Namespace: "default", OSS: store, AuthMw: mw}).Mux
}

func TestAgentPromptHTTP(t *testing.T) {
	handler := newPromptFixture(t, ossfake.NewMemory())
	request := func(method, path, token, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/"+path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s %s for %s = %d, want %d: %s", method, path, token, res.Code, status, res.Body.String())
		}
		return res
	}
	const worker = "workers/prompt-worker"
	const path = worker + "/prompt"
	var snapshot agentPromptResponse
	read := func(actor string) {
		t.Helper()
		res := request("GET", path, actor, "", 200)
		if err := json.Unmarshal(res.Body.Bytes(), &snapshot); err != nil || res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("invalid prompt response: %s (%v)", res.Body.String(), err)
		}
	}
	writeBody := func(content, etag string) string {
		body, _ := json.Marshal(agentconfig.UserPrompt{Content: content, ETag: etag})
		return string(body)
	}
	read("fixture-worker")
	if snapshot.Content != "Initial worker instructions" || snapshot.CanEdit {
		t.Fatalf("unexpected default snapshot: %+v", snapshot)
	}
	initial := writeBody("updated", snapshot.ETag)
	request("GET", path, "unknown", "", 401)
	request("GET", path, "fixture-other-worker", "", 403)
	request("PUT", path, "fixture-other-manager", initial, 403)
	request("GET", "managers/default/prompt", "fixture-other-manager", "", 403)
	request("GET", "workers/legacy/prompt", "fixture-admin", "", 404)
	request("PUT", path, "fixture-worker", initial, 403)
	request("PUT", path, "fixture-leader", initial, 404)
	for _, field := range []string{"approvalEventId", "sourceEventId"} {
		body, _ := json.Marshal(map[string]string{"content": "forged", "etag": snapshot.ETag, field: "$admin-event"})
		request("PUT", path, "fixture-leader", string(body), 404)
		request("PUT", path, "fixture-manager", string(body), 400)
	}
	for _, header := range []string{"X-AgentTeams-Origin-Event-ID", "X-AgentTeams-Source-Event-ID"} {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/"+path, bytes.NewBufferString(initial))
		req.Header.Set("Authorization", "Bearer fixture-leader")
		req.Header.Set(header, "$admin-event")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != http.StatusNotFound {
			t.Fatalf("caller-supplied %s returned %d: %s", header, res.Code, res.Body.String())
		}
	}
	request("PUT", path, "fixture-manager", initial, 204)
	request("PUT", path, "fixture-admin", initial, 412)
	read("fixture-viewer")
	if snapshot.CanEdit {
		t.Fatalf("Matrix viewer can edit: %+v", snapshot)
	}
	impersonation := httptest.NewRequest(http.MethodPut, "/api/v1/"+path, bytes.NewBufferString(writeBody("forged", snapshot.ETag)))
	impersonation.Header.Set("Authorization", "Bearer fixture-viewer")
	impersonation.Header.Set("X-AgentTeams-User", "editor")
	impersonation.Header.Set("X-AgentTeams-User-Level", "1")
	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, impersonation)
	if denied.Code != http.StatusForbidden {
		t.Fatalf("Matrix viewer impersonated an editor: %d %s", denied.Code, denied.Body.String())
	}
	for _, agent := range []struct{ path, token string }{
		{worker, "fixture-worker"}, {"workers/prompt-leader", "fixture-leader"},
	} {
		legacy := request("PUT", agent.path, "fixture-admin", `{"allowSelfPromptEdit":true}`, 200)
		if bytes.Contains(legacy.Body.Bytes(), []byte("allowSelfPromptEdit")) {
			t.Fatalf("retired Worker setting still returned: %s", legacy.Body.String())
		}
		current := request("GET", agent.path+"/prompt", agent.token, "", 200)
		var own agentPromptResponse
		if err := json.Unmarshal(current.Body.Bytes(), &own); err != nil || own.CanEdit {
			t.Fatalf("unexpected own-prompt permissions: %s (%v)", current.Body.String(), err)
		}
		request("PUT", agent.path+"/prompt", agent.token, writeBody("autonomous edit", own.ETag), 403)
	}
	request("PUT", path, "fixture-manager", writeBody("", snapshot.ETag), 204)
	read("fixture-human")
	if snapshot.Content != "" || !snapshot.CanEdit {
		t.Fatalf("empty prompt or Human access lost: %+v", snapshot)
	}
	request("PUT", path, "fixture-human", writeBody("authorized human", snapshot.ETag), 204)
	read("fixture-worker")
	request("PUT", path, "fixture-worker", writeBody("must not save", snapshot.ETag), 403)
	request("GET", "managers/default/prompt", "fixture-manager", "", 200)
	request("GET", "managers/default/prompt", "fixture-human", "", 404)
}

func TestAgentPromptDirectMatrixIdentity(t *testing.T) {
	matrixEndpoint := os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_MATRIX")
	storageEndpoint := os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_S3")
	if matrixEndpoint == "" || storageEndpoint == "" {
		t.Skip("requires disposable Matrix and MinIO services")
	}
	ctx := t.Context()
	homeserver := matrix.NewTuwunelClient(matrix.Config{
		ServerURL: matrixEndpoint, Domain: "prompt.local", RegistrationToken: "prompt-matrix-fixture",
	}, nil)
	suffix := fmt.Sprint(time.Now().UnixMilli())
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name + suffix, Namespace: "default"}
	}
	matrixHuman := func(name string, level int) (*v1beta1.Human, string) {
		t.Helper()
		human := &v1beta1.Human{ObjectMeta: meta(name), Spec: v1beta1.HumanSpec{PermissionLevel: level}}
		account, err := homeserver.EnsureUser(ctx, matrix.EnsureUserRequest{Username: human.Name})
		if err != nil {
			t.Fatal(err)
		}
		human.Status.MatrixUserID = account.UserID
		return human, account.AccessToken
	}
	admin, adminToken := matrixHuman("editor", 1)
	viewer, viewerToken := matrixHuman("viewer", 2)
	worker := &v1beta1.Worker{ObjectMeta: meta("prompt-worker"), Spec: v1beta1.WorkerSpec{Runtime: "codex"}}
	worker.Annotations = map[string]string{v1beta1.AnnotationPromptSource: v1beta1.PromptSourceWorkspace}
	team := &v1beta1.Team{ObjectMeta: meta("prompt-team"), Spec: v1beta1.TeamSpec{
		WorkerMembers: []v1beta1.TeamWorkerRef{{Name: worker.Name, Role: "worker"}},
	}}
	viewer.Spec.AccessibleTeams = []string{team.Name}
	api := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(admin, viewer, worker, team).Build()
	store := oss.NewMinIOClient(oss.Config{Endpoint: storageEndpoint, AccessKey: "prompt-fixture", SecretKey: "prompt-fixture-password", Bucket: "prompt-six-harness"})
	if err := store.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	prompts := agentconfig.UserPromptStore{Storage: store}
	if err := prompts.Create(ctx, worker.Name, "previous prompt"); err != nil {
		t.Fatal(err)
	}
	defer store.DeleteObject(context.Background(), "agents/"+worker.Name+"/AGENTS.md")
	current, err := prompts.Read(ctx, worker.Name)
	if err != nil {
		t.Fatal(err)
	}
	authentication := authpkg.NewMatrixTokenAuthenticator(api, "default", homeserver)
	mw := authpkg.NewMiddleware(authentication, nil, authpkg.NewAuthorizer(), api, "default")
	handler := NewHTTPServer(":0", ServerDeps{Client: api, APIReader: api, Namespace: "default", OSS: store, AuthMw: mw}).Mux
	for _, actor := range []struct {
		token string
		want  int
	}{
		{viewerToken, http.StatusForbidden},
		{adminToken, http.StatusNoContent},
	} {
		input, _ := json.Marshal(agentconfig.UserPrompt{Content: "updated prompt", ETag: current.ETag})
		req := httptest.NewRequest(http.MethodPut, "/api/v1/workers/"+worker.Name+"/prompt", bytes.NewReader(input))
		req.Header.Set("Authorization", "Bearer "+actor.token)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != actor.want {
			t.Fatalf("Matrix user write = %d, want %d: %s", res.Code, actor.want, res.Body.String())
		}
	}
	saved, err := prompts.Read(ctx, worker.Name)
	if err != nil || saved.Content != "updated prompt" || saved.ETag == current.ETag {
		t.Fatalf("unexpected saved prompt: %+v (%v)", saved, err)
	}
}

// Run the real route wiring against isolated MinIO for the native/browser smoke.
func TestServeAgentPromptSmokeFixture(t *testing.T) {
	address := os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_ADDR")
	if address == "" {
		t.Skip("no smoke fixture address")
	}
	bucket := os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_BUCKET")
	if bucket == "" {
		bucket = "prompt-fixture"
	}
	store := oss.NewMinIOClient(oss.Config{Endpoint: os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_S3"),
		AccessKey: "prompt-fixture", SecretKey: "prompt-fixture-password", Bucket: bucket})
	if err := store.EnsureBucket(t.Context()); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("fixture available on %s", listener.Addr())
	t.Fatal(http.Serve(listener, newPromptFixture(t, store)))
}
