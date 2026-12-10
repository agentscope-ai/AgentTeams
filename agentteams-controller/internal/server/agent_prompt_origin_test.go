package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func signTestPromptOrigin(t *testing.T, key ed25519.PrivateKey, claims promptOriginClaims) string {
	t.Helper()
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	return body + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(body)))
}

func TestPromptOriginProofScope(t *testing.T) {
	publicKey, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	valid := promptOriginClaims{
		PromptOriginRequest: agentconfig.PromptOriginRequest{
			Target: "worker", Method: http.MethodPut, ETag: "snapshot",
			ContentSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("new prompt"))),
		},
		SourceEventID: "$current", Leader: "leader", Nonce: base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
		IssuedAt: now.Unix(), ExpiresAt: now.Add(30 * time.Second).Unix(),
	}
	verifier := promptOriginVerifier{key: publicKey}
	proof := signTestPromptOrigin(t, key, valid)
	verified := verifier.verify(proof, http.MethodPut, "leader", "worker")
	if verified == nil || !verified.matches("new prompt", "snapshot") || verified.matches("other prompt", "snapshot") ||
		verified.matches("new prompt", "other snapshot") {
		t.Fatal("valid proof did not bind the target revision and prompt content")
	}
	for _, input := range []struct {
		name, method, caller, target string
	}{
		{"different method", http.MethodGet, "leader", "worker"},
		{"different leader", http.MethodPut, "other", "worker"},
		{"different target", http.MethodPut, "leader", "other"},
	} {
		t.Run(input.name, func(t *testing.T) {
			if verifier.verify(proof, input.method, input.caller, input.target) != nil {
				t.Fatal("proof accepted outside its operation")
			}
		})
	}
	valid.ExpiresAt = now.Add(2 * time.Minute).Unix()
	if verifier.verify(signTestPromptOrigin(t, key, valid), http.MethodPut, "leader", "worker") != nil {
		t.Fatal("proof exceeded the turn validity limit")
	}
	if (promptOriginVerifier{}).verify(proof, http.MethodPut, "leader", "worker") != nil {
		t.Fatal("an unconfigured Controller accepted a signed proof")
	}
}

func TestAgentPromptVerifiedDelegation(t *testing.T) {
	matrixEndpoint, storageEndpoint := os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_MATRIX"), os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_S3")
	if matrixEndpoint == "" || storageEndpoint == "" {
		t.Skip("requires disposable Matrix and MinIO services")
	}
	ctx := t.Context()
	matrixClient := matrix.NewTuwunelClient(matrix.Config{ServerURL: matrixEndpoint, Domain: "prompt.local", RegistrationToken: "prompt-matrix-fixture"}, nil)
	suffix := fmt.Sprint(time.Now().UnixNano())
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name + suffix, Namespace: "default"}
	}
	account := func(name string) *matrix.UserCredentials {
		t.Helper()
		user, err := matrixClient.EnsureUser(ctx, matrix.EnsureUserRequest{Username: name})
		if err != nil {
			t.Fatal(err)
		}
		return user
	}
	agent := func(name string) *v1beta1.Worker {
		worker := &v1beta1.Worker{ObjectMeta: meta(name), Spec: v1beta1.WorkerSpec{Runtime: "codex"}}
		worker.Annotations = map[string]string{v1beta1.AnnotationPromptSource: v1beta1.PromptSourceWorkspace}
		return worker
	}
	leader, worker := agent("lead"), agent("work")
	leaderUser, adminUser, ordinaryUser := account(leader.Name), account(meta("teamadmin").Name), account(meta("ordinary").Name)
	room, err := matrixClient.CreateRoom(ctx, matrix.CreateRoomRequest{Name: "Prompt verification", CreatorToken: adminUser.AccessToken,
		Invite: []string{leaderUser.UserID, ordinaryUser.UserID}})
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{leaderUser.AccessToken, ordinaryUser.AccessToken} {
		if err := matrixClient.JoinRoom(ctx, room.RoomID, token); err != nil {
			t.Fatal(err)
		}
	}
	send := func(roomID, token string) string {
		t.Helper()
		body := bytes.NewBufferString(`{"msgtype":"m.text","body":"Please update the prompt"}`)
		path := matrixEndpoint + "/_matrix/client/v3/rooms/" + url.PathEscape(roomID) + "/send/m.room.message/" + fmt.Sprint(time.Now().UnixNano())
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var event struct {
			ID string `json:"event_id"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&event); err != nil || resp.StatusCode != 200 || event.ID == "" {
			t.Fatalf("Matrix send = %d (%v)", resp.StatusCode, err)
		}
		return event.ID
	}
	validEvent := send(room.RoomID, adminUser.AccessToken)
	ordinaryEvent := send(room.RoomID, ordinaryUser.AccessToken)
	outside, err := matrixClient.CreateRoom(ctx, matrix.CreateRoomRequest{Name: "Unrelated room", CreatorToken: adminUser.AccessToken, Invite: []string{ordinaryUser.UserID}})
	if err != nil {
		t.Fatal(err)
	}
	otherEvent := send(outside.RoomID, adminUser.AccessToken)
	admin := &v1beta1.Human{ObjectMeta: meta("teamadmin"), Spec: v1beta1.HumanSpec{PermissionLevel: 2}, Status: v1beta1.HumanStatus{MatrixUserID: adminUser.UserID}}
	ordinary := &v1beta1.Human{ObjectMeta: meta("ordinary"), Spec: v1beta1.HumanSpec{PermissionLevel: 2}, Status: v1beta1.HumanStatus{MatrixUserID: ordinaryUser.UserID}}
	team := &v1beta1.Team{ObjectMeta: meta("team"), Spec: v1beta1.TeamSpec{AllowLeaderPromptEdit: true,
		Admin: &v1beta1.TeamAdminSpec{Name: admin.Name, MatrixUserID: adminUser.UserID},
		WorkerMembers: []v1beta1.TeamWorkerRef{
			{Name: leader.Name, Role: "team_leader"}, {Name: worker.Name, Role: "worker"},
		}}, Status: v1beta1.TeamStatus{TeamRoomID: room.RoomID}}
	k8s := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(team, leader, worker, admin, ordinary).Build()
	store := oss.NewMinIOClient(oss.Config{Endpoint: storageEndpoint, AccessKey: "prompt-fixture", SecretKey: "prompt-fixture-password", Bucket: "prompt-six-harness"})
	if err := store.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	prompts := agentconfig.UserPromptStore{Storage: store}
	for _, name := range []string{worker.Name, leader.Name} {
		if err := prompts.Create(ctx, name, "previous prompt"); err != nil {
			t.Fatal(err)
		}
		defer store.DeleteObject(context.Background(), "agents/"+name+"/AGENTS.md")
	}
	key, signer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	creds := &service.FileCredentialStore{Dir: t.TempDir()}
	if err := creds.Save(ctx, leader.Name, &service.WorkerCredentials{MatrixToken: leaderUser.AccessToken}); err != nil {
		t.Fatal(err)
	}
	provisioner := service.NewProvisioner(service.ProvisionerConfig{Creds: creds})
	tokens := promptFixtureTokens{"fixture-leader": {Role: authpkg.RoleTeamLeader, Username: leader.Name, Team: team.Name}}
	mw := authpkg.NewMiddleware(tokens, nil, authpkg.NewAuthorizer(), k8s, "default")
	handler := NewHTTPServer(":0", ServerDeps{Client: k8s, APIReader: k8s, Namespace: "default", OSS: store, AuthMw: mw,
		MatrixClient: matrixClient, Provisioner: provisioner, PromptOriginPublicKey: base64.RawURLEncoding.EncodeToString(key)}).Mux
	cliEndpoint := httptest.NewServer(handler)
	defer cliEndpoint.Close()
	issue := func(method, target, event, etag, content string) promptOriginClaims {
		nonce := make([]byte, 16)
		if _, err := rand.Read(nonce); err != nil {
			t.Fatal(err)
		}
		claims := promptOriginClaims{SourceEventID: event, Leader: leader.Name,
			PromptOriginRequest: agentconfig.PromptOriginRequest{Target: target, Method: method, ETag: etag},
			Nonce:               base64.RawURLEncoding.EncodeToString(nonce),
			IssuedAt:            time.Now().Unix(), ExpiresAt: time.Now().Add(30 * time.Second).Unix()}
		if method == http.MethodPut {
			claims.ContentSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
		}
		return claims
	}
	request := func(method, target, proof, etag, content string, want int) {
		t.Helper()
		data, _ := json.Marshal(agentconfig.UserPrompt{Content: content, ETag: etag})
		r := httptest.NewRequest(method, "/api/v1/workers/"+target+"/prompt", bytes.NewReader(data))
		r.Header.Set("Authorization", "Bearer fixture-leader")
		r.Header.Set(agentconfig.PromptOriginHeader, proof)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		if response.Code != want {
			t.Fatalf("%s %s: status = %d, want %d (%s)", method, target, response.Code, want, response.Body)
		}
	}
	start, err := prompts.Read(ctx, worker.Name)
	if err != nil {
		t.Fatal(err)
	}
	const update = "verified prompt"
	request(http.MethodGet, worker.Name, signTestPromptOrigin(t, signer, issue(http.MethodGet, worker.Name, validEvent, "", "")), "", "", 200)
	request(http.MethodPut, worker.Name, validEvent, start.ETag, update, 404)
	for _, untrusted := range []string{ordinaryEvent, otherEvent} {
		claims := issue(http.MethodPut, worker.Name, untrusted, start.ETag, update)
		request(http.MethodPut, worker.Name, signTestPromptOrigin(t, signer, claims), start.ETag, update, 404)
	}
	stale := issue(http.MethodPut, worker.Name, validEvent, start.ETag, update)
	stale.IssuedAt, stale.ExpiresAt = time.Now().Add(-2*time.Minute).Unix(), time.Now().Add(-time.Minute).Unix()
	request(http.MethodPut, worker.Name, signTestPromptOrigin(t, signer, stale), start.ETag, update, 404)
	_, rogue, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, worker.Name, signTestPromptOrigin(t, rogue, issue(http.MethodPut, worker.Name, validEvent, start.ETag, update)), start.ETag, update, 404)
	proof := signTestPromptOrigin(t, signer, issue(http.MethodPut, worker.Name, validEvent, start.ETag, update))
	request(http.MethodPut, worker.Name, proof, start.ETag, "substituted prompt", 404)
	request(http.MethodPut, leader.Name, proof, start.ETag, update, 403)
	request(http.MethodPut, worker.Name, proof, start.ETag, update, 204)
	request(http.MethodPut, worker.Name, proof, start.ETag, update, 409)
	saved, err := prompts.Read(ctx, worker.Name)
	if err != nil || saved.Content != update || saved.ETag == start.ETag {
		t.Fatalf("unexpected Worker revision: %+v (%v)", saved, err)
	}
	staleWrite := signTestPromptOrigin(t, signer, issue(http.MethodPut, worker.Name, validEvent, start.ETag, "stale edit"))
	request(http.MethodPut, worker.Name, staleWrite, start.ETag, "stale edit", 412)
	own, err := prompts.Read(ctx, leader.Name)
	if err != nil {
		t.Fatal(err)
	}
	title := "Leader prompt via TeamAdmin"
	ownClaims := issue(http.MethodPut, leader.Name, validEvent, own.ETag, title)
	proof = signTestPromptOrigin(t, signer, ownClaims)
	if cli := os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_AGT"); cli != "" {
		file := filepath.Join(t.TempDir(), "AGENTS.md")
		if err := os.WriteFile(file, []byte(title), 0600); err != nil {
			t.Fatal(err)
		}
		dir, err := os.MkdirTemp("/tmp", "at-prompt-relay-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		socket := filepath.Join(dir, "relay.sock")
		listener, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		nativeScript := os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_NATIVE_SCRIPT")
		if nativeScript != "" {
			if err := os.Chmod(dir, 0711); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(socket, 1000, 1000); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(socket, 0600); err != nil {
				t.Fatal(err)
			}
		}
		relayResult := make(chan error, 1)
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				relayResult <- err
				return
			}
			defer conn.Close()
			var input agentconfig.PromptOriginRequest
			if err := json.NewDecoder(conn).Decode(&input); err != nil {
				relayResult <- err
				return
			}
			if input != ownClaims.PromptOriginRequest {
				relayResult <- fmt.Errorf("relay received unexpected operation metadata: %+v", input)
				return
			}
			relayResult <- json.NewEncoder(conn).Encode(proof)
		}()
		cmd := exec.CommandContext(ctx, cli, "prompt", "set", "--worker", leader.Name, "--file", file, "--etag", own.ETag)
		if nativeScript != "" {
			python := os.Getenv("AGENTTEAMS_PROMPT_FIXTURE_NATIVE_PYTHON")
			cmd = exec.CommandContext(ctx, python, nativeScript, cli, leader.Name, file, own.ETag)
		}
		cmd.Env = append(os.Environ(), "AGENTTEAMS_CONTROLLER_URL="+cliEndpoint.URL,
			"AGENTTEAMS_AUTH_TOKEN=fixture-leader", "AGENTTEAMS_PROMPT_ORIGIN_SOCKET="+socket)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Leader CLI: %v: %s", err, output)
		} else if nativeScript != "" {
			t.Log(string(output))
		}
		select {
		case err := <-relayResult:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("native command did not contact the protected prompt relay")
		}
	} else {
		request(http.MethodPut, leader.Name, proof, own.ETag, title, 204)
	}
	saved, err = prompts.Read(ctx, leader.Name)
	if err != nil || saved.Content != title {
		t.Fatalf("unexpected Leader revision: %+v (%v)", saved, err)
	}
	team.Spec.AllowLeaderPromptEdit = false
	if err := k8s.Update(ctx, team); err != nil {
		t.Fatal(err)
	}
	revoked := issue(http.MethodPut, leader.Name, validEvent, saved.ETag, "edit after revocation")
	request(http.MethodPut, leader.Name, signTestPromptOrigin(t, signer, revoked), saved.ETag, "edit after revocation", 404)
}
