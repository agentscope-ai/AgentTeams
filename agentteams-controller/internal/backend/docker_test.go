package backend

import (
	"archive/tar"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"k8s.io/client-go/tools/record"
)

// mockDockerAPI creates a test HTTP server that simulates Docker Engine API responses.
func mockDockerAPI(t *testing.T) *httptest.Server {
	t.Helper()

	// In-memory container store
	containers := map[string]map[string]interface{}{}
	// In-memory image store (pre-populated with common test images)
	images := map[string]bool{
		"agentteams/worker-agent:latest": true,
		"agentteams/copaw-worker:latest": true,
		"img:latest":                     true,
	}

	mux := http.NewServeMux()

	// GET /images/{name}/json — check if image exists
	mux.HandleFunc("GET /images/", func(w http.ResponseWriter, r *http.Request) {
		// Extract image name from path (strip /images/ prefix and /json suffix)
		path := strings.TrimPrefix(r.URL.Path, "/images/")
		path = strings.TrimSuffix(path, "/json")
		if images[path] {
			json.NewEncoder(w).Encode(map[string]string{"Id": "sha256-" + path})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"message": "not found"})
	})

	// POST /images/create — pull image
	mux.HandleFunc("POST /images/create", func(w http.ResponseWriter, r *http.Request) {
		fromImage := r.URL.Query().Get("fromImage")
		if fromImage != "" {
			images[fromImage] = true
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"Pull complete"}`))
	})

	// POST /containers/create?name=xxx
	mux.HandleFunc("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		if _, exists := containers[name]; exists {
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]string{"message": "conflict"})
			return
		}
		var body map[string]interface{}
		json.NewDecoder(r.Body).Decode(&body)
		id := fmt.Sprintf("sha256-%s", name)
		containers[name] = map[string]interface{}{
			"Id":    id,
			"Name":  "/" + name,
			"State": map[string]interface{}{"Status": "created"},
			"Image": body["Image"],
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"Id": id})
	})

	// POST /containers/{id}/start
	mux.HandleFunc("POST /containers/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		for _, c := range containers {
			if c["Id"] == id || c["Name"] == "/"+id {
				state := c["State"].(map[string]interface{})
				state["Status"] = "running"
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"message": "not found"})
	})

	// POST /containers/{id}/stop
	mux.HandleFunc("POST /containers/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		for _, c := range containers {
			if c["Id"] == id || c["Name"] == "/"+id {
				state := c["State"].(map[string]interface{})
				state["Status"] = "exited"
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"message": "not found"})
	})

	// GET /containers/{id}/json
	mux.HandleFunc("GET /containers/{id}/json", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		for _, c := range containers {
			if c["Id"] == id || c["Name"] == "/"+id {
				json.NewEncoder(w).Encode(c)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"message": "not found"})
	})

	// DELETE /containers/{id}
	mux.HandleFunc("DELETE /containers/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		for name, c := range containers {
			if c["Id"] == id || c["Name"] == "/"+id {
				delete(containers, name)
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"message": "not found"})
	})

	// GET /containers/json (list)
	mux.HandleFunc("GET /containers/json", func(w http.ResponseWriter, r *http.Request) {
		var result []map[string]interface{}
		for name, c := range containers {
			state := c["State"].(map[string]interface{})
			result = append(result, map[string]interface{}{
				"Id":    c["Id"],
				"Names": []string{"/" + name},
				"State": state["Status"],
			})
		}
		if result == nil {
			result = []map[string]interface{}{}
		}
		json.NewEncoder(w).Encode(result)
	})

	return httptest.NewServer(mux)
}

func newTestDockerBackend(t *testing.T, serverURL string) *DockerBackend {
	t.Helper()
	b := &DockerBackend{
		config: DockerConfig{
			WorkerImage:      "agentteams/worker-agent:latest",
			CopawWorkerImage: "agentteams/copaw-worker:latest",
			DefaultNetwork:   "agentteams-net",
		},
		containerPrefix: "agentteams-worker-",
		client: &http.Client{
			Transport: &testTransport{serverURL: serverURL},
		},
	}
	return b
}

// testTransport redirects requests from http://localhost/... to the test server.
type testTransport struct {
	serverURL string
}

func (t *testTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.URL.Scheme = "http"
	req.URL.Host = strings.TrimPrefix(t.serverURL, "http://")
	return http.DefaultTransport.RoundTrip(req)
}

func TestDockerCreate(t *testing.T) {
	srv := mockDockerAPI(t)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	result, err := b.Create(context.Background(), CreateRequest{
		Name:    "alice",
		Image:   "agentteams/worker-agent:latest",
		Network: "agentteams-net",
		Env:     map[string]string{"AGENTTEAMS_WORKER_NAME": "alice"},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if result.Name != "alice" {
		t.Errorf("expected name alice, got %s", result.Name)
	}
	if result.Backend != "docker" {
		t.Errorf("expected backend docker, got %s", result.Backend)
	}
	if result.DeploymentMode != DeployLocal {
		t.Errorf("expected deployment_mode local, got %s", result.DeploymentMode)
	}
	if result.Status != StatusRunning {
		t.Errorf("expected status running, got %s", result.Status)
	}
	if result.ContainerID == "" {
		t.Error("expected non-empty container ID")
	}
}

func TestDockerCreateProjectsAuthTokenFileBeforeStart(t *testing.T) {
	var createPayload dockerCreatePayload
	var projectedName string
	var projectedToken string
	var projectedOwner [3]int
	var events []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containers/{id}/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"Config":{"User":"runtime"}}`)
	})
	mux.HandleFunc("GET /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("path") != "/etc/passwd" {
			t.Errorf("unexpected archive path: %s", r.URL.Query().Get("path"))
			w.WriteHeader(http.StatusNotFound)
			return
		}
		data := "root:x:0:0:root:/root:/bin/sh\nruntime:x:10001:10002::/home/runtime:/bin/sh\n"
		archive := tar.NewWriter(w)
		_ = archive.WriteHeader(&tar.Header{Name: "passwd", Mode: 0644, Size: int64(len(data))})
		_, _ = io.WriteString(archive, data)
		_ = archive.Close()
	})
	mux.HandleFunc("GET /images/", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "sha256-worker"})
	})
	mux.HandleFunc("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		events = append(events, "create")
		if err := json.NewDecoder(r.Body).Decode(&createPayload); err != nil {
			t.Fatalf("decode create payload: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "worker-id"})
	})
	mux.HandleFunc("POST /containers/{id}/exec", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "exec-id"})
	})
	mux.HandleFunc("POST /exec/{id}/start", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /exec/{id}/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"Running": false, "ExitCode": 0})
	})
	mux.HandleFunc("PUT /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		events = append(events, "project")
		tr := tar.NewReader(r.Body)
		hdr, err := tr.Next()
		if err != nil {
			t.Fatalf("read projected token header: %v", err)
		}
		projectedName = hdr.Name
		projectedOwner = [3]int{hdr.Uid, hdr.Gid, int(hdr.Mode)}
		content, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read projected token: %v", err)
		}
		projectedToken = string(content)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /containers/{id}/start", func(w http.ResponseWriter, _ *http.Request) {
		events = append(events, "start")
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	_, err := b.Create(context.Background(), CreateRequest{
		Name:          "alice",
		Image:         "agentteams/worker-agent:latest",
		Env:           map[string]string{"AGENTTEAMS_WORKER_NAME": "alice"},
		AuthToken:     "secret-token",
		AuthTokenFile: "/var/run/secrets/agentteams/token",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if strings.Join(events, ",") != "create,project,start" {
		t.Fatalf("events=%v, want create, project, start", events)
	}
	if projectedName != "token" || projectedToken != "secret-token" {
		t.Fatalf("projected file=%q content=%q", projectedName, projectedToken)
	}
	if projectedOwner != ([3]int{10001, 10002, 0400}) {
		t.Fatalf("token UID/GID/mode = %v", projectedOwner)
	}
	env := strings.Join(createPayload.Env, "\n")
	if strings.Contains(env, "AGENTTEAMS_AUTH_TOKEN=secret-token") {
		t.Fatalf("create env contains plaintext token: %v", createPayload.Env)
	}
	if !strings.Contains(env, "AGENTTEAMS_AUTH_TOKEN_FILE=/var/run/secrets/agentteams/token") {
		t.Fatalf("create env missing token file: %v", createPayload.Env)
	}
	if createPayload.HostConfig == nil || !containsString(createPayload.HostConfig.Binds, "agentteams-worker-alice-auth:/var/run/secrets/agentteams") {
		t.Fatalf("auth volume bind missing: %+v", createPayload.HostConfig)
	}
}

func TestDockerProjectAuthTokenAtomicallyReplacesRunningWorkerFile(t *testing.T) {
	var projectedName string
	var projectedToken string
	var projectedOwner [3]int
	var execCommand []string
	var execUser string
	var events []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containers/{id}/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"Config":{"User":"runtime"}}`)
	})
	mux.HandleFunc("GET /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("path") != "/etc/passwd" {
			t.Errorf("unexpected archive path: %s", r.URL.Query().Get("path"))
			w.WriteHeader(http.StatusNotFound)
			return
		}
		data := "root:x:0:0:root:/root:/bin/sh\nruntime:x:10001:10002::/home/runtime:/bin/sh\n"
		archive := tar.NewWriter(w)
		_ = archive.WriteHeader(&tar.Header{Name: "passwd", Mode: 0644, Size: int64(len(data))})
		_, _ = io.WriteString(archive, data)
		_ = archive.Close()
	})
	mux.HandleFunc("PUT /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		events = append(events, "project-next")
		tr := tar.NewReader(r.Body)
		hdr, err := tr.Next()
		if err != nil {
			t.Fatalf("read projected token header: %v", err)
		}
		projectedName = hdr.Name
		projectedOwner = [3]int{hdr.Uid, hdr.Gid, int(hdr.Mode)}
		content, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read projected token: %v", err)
		}
		projectedToken = string(content)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /containers/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		events = append(events, "create-exec")
		var payload struct {
			Cmd  []string `json:"Cmd"`
			User string   `json:"User"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode exec payload: %v", err)
		}
		execCommand, execUser = payload.Cmd, payload.User
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "exec-id"})
	})
	mux.HandleFunc("POST /exec/{id}/start", func(w http.ResponseWriter, _ *http.Request) {
		events = append(events, "start-exec")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /exec/{id}/json", func(w http.ResponseWriter, _ *http.Request) {
		events = append(events, "inspect-exec")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"Running": false, "ExitCode": 0})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	if err := b.ProjectAuthToken(context.Background(), "alice", "rotated-token"); err != nil {
		t.Fatalf("ProjectAuthToken failed: %v", err)
	}
	if projectedName != "token.next" || projectedToken != "rotated-token" {
		t.Fatalf("projected file=%q content=%q", projectedName, projectedToken)
	}
	if projectedOwner != ([3]int{10001, 10002, 0400}) {
		t.Fatalf("token UID/GID/mode = %v", projectedOwner)
	}
	// ProjectAuthToken writes via writeContainerFileWithMode directly
	// (NOT WriteFile), so no parent mkdir runs — the sequence is
	// archive PUT (token.next) → mv (exec). The Create path projects the
	// initial token the same way, before the container starts, where an
	// exec would 409.
	if strings.Join(events, ",") != "project-next,create-exec,start-exec,inspect-exec" {
		t.Fatalf("events=%v", events)
	}
	if execUser != "0:0" {
		t.Fatalf("rename user = %q, want root in the container", execUser)
	}
	wantCommand := "mv,-f,/var/run/secrets/agentteams/token.next,/var/run/secrets/agentteams/token"
	if strings.Join(execCommand, ",") != wantCommand {
		t.Fatalf("exec command=%v, want %s", execCommand, wantCommand)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestDockerCreateConflict(t *testing.T) {
	srv := mockDockerAPI(t)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	_, err := b.Create(context.Background(), CreateRequest{Name: "alice", Image: "img:latest"})
	if err != nil {
		t.Fatalf("first create failed: %v", err)
	}

	// Second create should succeed — auto-deletes existing container and retries
	result, err := b.Create(context.Background(), CreateRequest{Name: "alice", Image: "img:latest"})
	if err != nil {
		t.Fatalf("second create should succeed (auto-delete+retry), got: %v", err)
	}
	if result.Name != "alice" {
		t.Errorf("expected name alice, got %s", result.Name)
	}
}

func TestDockerCreatePullsImage(t *testing.T) {
	srv := mockDockerAPI(t)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	// Use an image that doesn't exist in the mock store — it should be pulled
	result, err := b.Create(context.Background(), CreateRequest{
		Name:  "puller",
		Image: "custom/image:v2",
	})
	if err != nil {
		t.Fatalf("Create with image pull failed: %v", err)
	}
	if result.Status != StatusRunning {
		t.Errorf("expected running, got %s", result.Status)
	}
}

// captureCreateImagesServer is a minimal Docker mock that records the Image
// field of every POST /containers/create request. Other endpoints return the
// minimum responses required to make DockerBackend.Create succeed.
type capturedCreateBodies struct {
	payloads     []dockerCreatePayload
	imageLabels  map[string]string
	srv          *httptest.Server
	images       []string
	binds        [][]string
	volumeNames  []string
	dataArchives int
	dataUID      int
}

func (c *capturedCreateBodies) lastImage() string {
	if len(c.images) == 0 {
		return ""
	}
	return c.images[len(c.images)-1]
}

func captureCreateImagesServer(t *testing.T, volumeStatus int) *capturedCreateBodies {
	t.Helper()
	captured := &capturedCreateBodies{dataUID: 10302}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /images/", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"Id": "sha256-x", "Config": map[string]any{"Labels": captured.imageLabels}})
	})
	mux.HandleFunc("POST /volumes/create", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Name string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		captured.volumeNames = append(captured.volumeNames, body.Name)
		w.WriteHeader(volumeStatus)
		if volumeStatus != http.StatusCreated {
			_, _ = io.WriteString(w, `{"message":"volume driver unavailable"}`)
		}
	})
	mux.HandleFunc("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		var body dockerCreatePayload
		json.NewDecoder(r.Body).Decode(&body)
		captured.payloads = append(captured.payloads, body)
		captured.images = append(captured.images, body.Image)
		var binds []string
		if body.HostConfig != nil {
			binds = body.HostConfig.Binds
		}
		captured.binds = append(captured.binds, binds)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"Id": "sha256-test"})
	})
	mux.HandleFunc("PUT /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("path") != workerDataPath || q.Get("noOverwriteDirNonDir") != "1" {
			t.Error("unexpected archive target")
		}
		tr := tar.NewReader(r.Body)
		for _, name := range []string{"tools", "cache", "projects"} {
			h, err := tr.Next()
			if err != nil || h.Name != name || h.Typeflag != tar.TypeDir || h.Mode != 0750 || h.Uid != captured.dataUID || h.Gid != captured.dataUID {
				t.Errorf("invalid directory %v: %v", h, err)
			}
		}
		if _, err := tr.Next(); err != io.EOF {
			t.Error("unexpected data")
		}
		captured.dataArchives++
	})
	mux.HandleFunc("POST /containers/{id}/start", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /containers/{id}/json", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"Id":    "sha256-test",
			"State": map[string]interface{}{"Status": "running"},
		})
	})
	mux.HandleFunc("DELETE /containers/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	captured.srv = httptest.NewServer(mux)
	return captured
}

func TestDockerCreateKeepsWorkerVolumeOnReplacement(t *testing.T) {
	captured := captureCreateImagesServer(t, http.StatusCreated)
	defer captured.srv.Close()
	d := &DockerBackend{
		client:          &http.Client{Transport: &testTransport{serverURL: captured.srv.URL}},
		containerPrefix: "test-worker-",
	}
	ctx := context.Background()
	req := CreateRequest{
		Name: "reviewer", Runtime: RuntimeCodex, Image: "codex:test",
		Labels: map[string]string{"agentteams.io/worker": "reviewer"},
	}
	if _, err := d.Create(ctx, req); err != nil {
		t.Fatal(err)
	}
	req.Image = "codex:updated"
	if _, err := d.Create(ctx, req); err != nil {
		t.Fatal(err)
	}
	if len(captured.volumeNames) != 2 || captured.volumeNames[0] != "test-worker-reviewer-volume" || captured.volumeNames[1] != captured.volumeNames[0] {
		t.Fatalf("expected the same volume on both creates, got %v", captured.volumeNames)
	}
	for i, binds := range captured.binds {
		if len(binds) != 1 || binds[0] != "test-worker-reviewer-volume:/opt/agent-data" {
			t.Errorf("container creation %d used mounts %v", i+1, binds)
		}
	}
}

func TestDockerCreateWorkerVolumeScope(t *testing.T) {
	for _, tc := range []struct {
		runtime string
		enabled bool
	}{
		{RuntimeCodex, true}, {RuntimeQwenPaw, true}, {RuntimeHermes, true},
		{RuntimeDeepSeekHarness, true}, {RuntimeOpenHuman, true}, {RuntimeClaudeCode, true},
		{RuntimeOpenClaw, false}, {RuntimeOpenCode, false}, {RuntimeCopaw, false},
	} {
		t.Run(tc.runtime, func(t *testing.T) {
			captured := captureCreateImagesServer(t, http.StatusCreated)
			defer captured.srv.Close()
			d := newTestDockerBackend(t, captured.srv.URL)
			for _, worker := range []bool{true, false} {
				labels := map[string]string{}
				if worker {
					labels[v1beta1.LabelWorker] = "alice"
				}
				capturedBefore := len(captured.volumeNames)
				if _, err := d.Create(context.Background(), CreateRequest{
					Name: "alice", Runtime: tc.runtime, Image: "test:local", Labels: labels,
				}); err != nil {
					t.Fatal(err)
				}
				if got, want := len(captured.volumeNames) > capturedBefore, worker && tc.enabled; got != want {
					t.Fatalf("volume created for worker=%t runtime=%s: got %t, want %t", worker, tc.runtime, got, want)
				}
			}
		})
	}
}

func TestDockerCreateStartsCodexWorkerWithoutVolumeAndRecordsWarning(t *testing.T) {
	captured := captureCreateImagesServer(t, http.StatusInternalServerError)
	defer captured.srv.Close()
	recorder := record.NewFakeRecorder(1)
	d := &DockerBackend{
		config:          DockerConfig{EventRecorder: recorder},
		client:          &http.Client{Transport: &testTransport{serverURL: captured.srv.URL}},
		containerPrefix: "test-worker-",
	}
	result, err := d.Create(context.Background(), CreateRequest{
		Name: "reviewer", Runtime: RuntimeCodex, Image: "codex:test",
		Labels: map[string]string{v1beta1.LabelWorker: "reviewer"},
		Owner:  &v1beta1.Worker{},
	})
	if err != nil || result.Status != StatusRunning {
		t.Fatalf("expected the worker to start without a volume, got %+v, %v", result, err)
	}
	if len(captured.binds) != 1 || len(captured.binds[0]) != 0 {
		t.Fatalf("expected the failed volume to be omitted, got %v", captured.binds)
	}
	select {
	case warning := <-recorder.Events:
		if !strings.HasPrefix(warning, "Warning WorkerVolumeCreateFailed ") ||
			!strings.Contains(warning, "test-worker-reviewer-volume") || !strings.Contains(warning, "volume driver unavailable") {
			t.Fatalf("unexpected warning: %s", warning)
		}
	default:
		t.Fatal("no Warning event recorded")
	}
}

func TestDockerStatus(t *testing.T) {
	srv := mockDockerAPI(t)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	// Create a worker first
	_, err := b.Create(context.Background(), CreateRequest{Name: "bob", Image: "img:latest"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	result, err := b.Status(context.Background(), "bob")
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if result.Status != StatusRunning {
		t.Errorf("expected running, got %s", result.Status)
	}
}

func TestDockerStatusReadsActualCollaborationIdentity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Config":{"Env":["UNRELATED=value","AGENTTEAMS_AGENT_ROLE=team_leader","AGENTTEAMS_TEAM_NAME=alpha"]},"State":{"Status":"running"}}`))
	}))
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	result, err := b.Status(t.Context(), "leader")
	if err != nil {
		t.Fatal(err)
	}
	if result.AgentRole != "team_leader" || result.TeamName != "alpha" {
		t.Fatalf("collaboration identity = %q/%q, want team_leader/alpha", result.AgentRole, result.TeamName)
	}
}

func TestDockerStatusReportsOOMKill(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"State":{"Status":"exited","OOMKilled":true,"ExitCode":137,"Pid":0,"Running":false}}`))
	}))
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	result, err := b.Status(t.Context(), "worker")
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != StatusStopped || result.Message != "Container ran out of memory (OOMKilled)." {
		t.Fatalf("unexpected exited container status: %+v", result)
	}
}

func TestDockerStatusNotFound(t *testing.T) {
	srv := mockDockerAPI(t)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	result, err := b.Status(context.Background(), "nonexistent")
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if result.Status != StatusNotFound {
		t.Errorf("expected not_found, got %s", result.Status)
	}
}

func TestDockerStop(t *testing.T) {
	srv := mockDockerAPI(t)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	_, err := b.Create(context.Background(), CreateRequest{Name: "carol", Image: "img:latest"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := b.Stop(context.Background(), "carol"); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}

	result, err := b.Status(context.Background(), "carol")
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if result.Status != StatusStopped {
		t.Errorf("expected stopped, got %s", result.Status)
	}
}

func TestDockerStartStopped(t *testing.T) {
	srv := mockDockerAPI(t)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	_, err := b.Create(context.Background(), CreateRequest{Name: "dave", Image: "img:latest"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	b.Stop(context.Background(), "dave")

	if err := b.Start(context.Background(), "dave"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	result, err := b.Status(context.Background(), "dave")
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if result.Status != StatusRunning {
		t.Errorf("expected running after start, got %s", result.Status)
	}
}

func TestDockerDelete(t *testing.T) {
	srv := mockDockerAPI(t)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	_, err := b.Create(context.Background(), CreateRequest{Name: "eve", Image: "img:latest"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	if err := b.Delete(context.Background(), "eve"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	result, err := b.Status(context.Background(), "eve")
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if result.Status != StatusNotFound {
		t.Errorf("expected not_found after delete, got %s", result.Status)
	}
}

func TestDockerDeleteRemovesWorkerAuthVolume(t *testing.T) {
	var deletedVolume string
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /containers/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /volumes/{name}", func(w http.ResponseWriter, r *http.Request) {
		deletedVolume = r.PathValue("name")
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	if err := b.Delete(context.Background(), "alice"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if deletedVolume != "agentteams-worker-alice-auth" {
		t.Fatalf("deleted volume=%q", deletedVolume)
	}
}

func TestDockerDeleteNotFound(t *testing.T) {
	srv := mockDockerAPI(t)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	// Deleting a non-existent container should not error
	if err := b.Delete(context.Background(), "ghost"); err != nil {
		t.Errorf("Delete of non-existent should not error, got: %v", err)
	}
}

func TestNormalizeDockerStatus(t *testing.T) {
	cases := []struct {
		input    string
		expected WorkerStatus
	}{
		{"running", StatusRunning},
		{"Running", StatusRunning},
		{"exited", StatusStopped},
		{"dead", StatusStopped},
		{"created", StatusStopped},
		{"restarting", StatusStarting},
		{"paused", StatusUnknown},
		{"", StatusUnknown},
	}
	for _, tc := range cases {
		got := normalizeDockerStatus(tc.input)
		if got != tc.expected {
			t.Errorf("normalizeDockerStatus(%q) = %s, want %s", tc.input, got, tc.expected)
		}
	}
}

// TestDockerCreateResolvesImageFromRuntime verifies that the backend selects
// the correct image based on req.Runtime when req.Image is empty, and that an
// empty req.Runtime resolves to the caller-provided RuntimeFallback (which
// the worker / manager reconciler populates from
// AGENTTEAMS_DEFAULT_WORKER_RUNTIME / AGENTTEAMS_MANAGER_RUNTIME respectively).
func TestDockerCreateResolvesImageFromRuntime(t *testing.T) {
	cases := []struct {
		name      string
		runtime   string // CreateRequest.Runtime
		fallback  string // CreateRequest.RuntimeFallback
		wantImage string
	}{
		{"explicit_copaw_uses_copaw_image", RuntimeCopaw, "", "agentteams/copaw-worker:latest"},
		{"explicit_hermes_uses_hermes_image", RuntimeHermes, "", "agentteams/hermes-worker:latest"},
		{"explicit_qwenpaw_uses_qwenpaw_image", RuntimeQwenPaw, "", "agentteams/qwenpaw-worker:latest"},
		{"explicit_codex_uses_codex_image", RuntimeCodex, "", "agentteams/codex-harness:v1"},
		{"explicit_claudecode_uses_claudecode_image", RuntimeClaudeCode, "", "agentteams/claudecode-harness:v1"},
		{"explicit_deepseek_harness_uses_deepseek_harness_image", RuntimeDeepSeekHarness, "", "agentteams/deepseek-harness-worker:latest"},
		{"explicit_openclaw_uses_worker_image", RuntimeOpenClaw, "", "agentteams/worker-agent:latest"},
		{"empty_runtime_with_no_fallback_uses_codex_image", "", "", "agentteams/codex-harness:v1"},
		{"empty_runtime_with_copaw_fallback_uses_copaw_image", "", RuntimeCopaw, "agentteams/copaw-worker:latest"},
		{"empty_runtime_with_hermes_fallback_uses_hermes_image", "", RuntimeHermes, "agentteams/hermes-worker:latest"},
		{"empty_runtime_with_qwenpaw_fallback_uses_qwenpaw_image", "", RuntimeQwenPaw, "agentteams/qwenpaw-worker:latest"},
		{"empty_runtime_with_claudecode_fallback_uses_claudecode_image", "", RuntimeClaudeCode, "agentteams/claudecode-harness:v1"},
		{"explicit_runtime_overrides_fallback", RuntimeOpenClaw, RuntimeHermes, "agentteams/worker-agent:latest"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capturedImages := captureCreateImagesServer(t, http.StatusCreated)
			defer capturedImages.srv.Close()

			b := &DockerBackend{
				config: DockerConfig{
					WorkerImage:                "agentteams/worker-agent:latest",
					CopawWorkerImage:           "agentteams/copaw-worker:latest",
					HermesWorkerImage:          "agentteams/hermes-worker:latest",
					QwenPawWorkerImage:         "agentteams/qwenpaw-worker:latest",
					CodexWorkerImage:           "agentteams/codex-harness:v1",
					ClaudeCodeWorkerImage:      "agentteams/claudecode-harness:v1",
					DeepSeekHarnessWorkerImage: "agentteams/deepseek-harness-worker:latest",
					DefaultNetwork:             "agentteams-net",
				},
				containerPrefix: "agentteams-worker-",
				client: &http.Client{
					Transport: &testTransport{serverURL: capturedImages.srv.URL},
				},
			}

			_, err := b.Create(context.Background(), CreateRequest{
				Name:            "x",
				Runtime:         tc.runtime,
				RuntimeFallback: tc.fallback,
			})
			if err != nil {
				t.Fatalf("Create failed: %v", err)
			}
			if got := capturedImages.lastImage(); got != tc.wantImage {
				t.Fatalf("create body Image = %q, want %q", got, tc.wantImage)
			}
		})
	}
}

// TestDockerCreateRecreationKeepsLegacyCopawImage pins the legacy
// upgrade-compat regression (issue #1310): a CoPaw worker with an empty
// spec.image, recreated after a controller upgrade, must run on the image
// carried forward from the pre-upgrade deployment env (CopawWorkerImage,
// e.g. the old chart default higress-registry.../agentteams-copaw-worker
// plus the release's global image tag), not on the generic worker image or
// the built-in agentteams-copaw-worker:latest fallback. test-29 does not
// cover this case because it explicitly pins spec.image.
func TestDockerCreateRecreationKeepsLegacyCopawImage(t *testing.T) {
	capturedImages := captureCreateImagesServer(t, http.StatusCreated)
	defer capturedImages.srv.Close()

	// Same image test-29 pins as the legacy fingerprint (old chart default
	// resolved at v1.2.4) — one concrete value across chart check, gate,
	// and recreation coverage.
	legacyImage := "higress-registry.cn-hangzhou.cr.aliyuncs.com/agentteams/agentteams-copaw-worker:v1.2.4"
	b := &DockerBackend{
		config: DockerConfig{
			WorkerImage:      "agentteams/agentteams-worker:latest",
			CopawWorkerImage: legacyImage,
			DefaultNetwork:   "agentteams-net",
		},
		containerPrefix: "agentteams-worker-",
		client: &http.Client{
			Transport: &testTransport{serverURL: capturedImages.srv.URL},
		},
	}

	// Empty Image: legacy deployments resolve the image from the
	// deployment env (CopawWorkerImage above).
	_, err := b.Create(context.Background(), CreateRequest{
		Name:    "legacy-copaw",
		Runtime: RuntimeCopaw,
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if got := capturedImages.lastImage(); got != legacyImage {
		t.Fatalf("create body Image = %q, want the legacy env image %q", got, legacyImage)
	}
}

// TestDockerCreateBindsConsolePortToLoopback verifies that the automatically
// published worker console port (AGENTTEAMS_CONSOLE_PORT) is bound to
// 127.0.0.1 instead of all interfaces, and that workers without a console
// port do not publish any port.
func TestDockerCreateBindsConsolePortToLoopback(t *testing.T) {
	var payloads []dockerCreatePayload
	mux := http.NewServeMux()
	mux.HandleFunc("GET /images/", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "sha256-x"})
	})
	mux.HandleFunc("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		var body dockerCreatePayload
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode create payload: %v", err)
		}
		payloads = append(payloads, body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "sha256-test"})
	})
	mux.HandleFunc("POST /containers/{id}/start", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	result, err := b.Create(context.Background(), CreateRequest{
		Name:  "console-worker",
		Image: "img:latest",
		Env:   map[string]string{"AGENTTEAMS_CONSOLE_PORT": "8088"},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if result.ConsoleHostPort == "" {
		t.Fatal("expected ConsoleHostPort to be reported for console worker")
	}
	if len(payloads) != 1 {
		t.Fatalf("expected 1 create payload, got %d", len(payloads))
	}
	binds := payloads[0].HostConfig.PortBindings
	if len(binds) != 1 {
		t.Fatalf("expected exactly 1 port binding, got %v", binds)
	}
	binding, ok := binds["8088/tcp"]
	if !ok {
		t.Fatalf("expected binding for 8088/tcp, got %v", binds)
	}
	if len(binding) != 1 {
		t.Fatalf("expected 1 binding entry for 8088/tcp, got %v", binding)
	}
	if binding[0].HostIP != "127.0.0.1" {
		t.Errorf("console binding HostIp = %q, want 127.0.0.1", binding[0].HostIP)
	}
	if binding[0].HostPort != result.ConsoleHostPort {
		t.Errorf("console binding HostPort = %q, want %q (ConsoleHostPort)", binding[0].HostPort, result.ConsoleHostPort)
	}

	// A worker without AGENTTEAMS_CONSOLE_PORT must not publish any port.
	if _, err := b.Create(context.Background(), CreateRequest{
		Name:  "plain-worker",
		Image: "img:latest",
	}); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if len(payloads) != 2 {
		t.Fatalf("expected 2 create payloads, got %d", len(payloads))
	}
	plain := payloads[1].HostConfig
	if plain != nil && len(plain.PortBindings) != 0 {
		t.Errorf("worker without console port must not publish ports, got %v", plain.PortBindings)
	}
}

// TestBuildCreatePayloadPreservesExplicitPortMappingHostIP verifies that
// explicit port mappings requested via CreateRequest.Ports keep their HostIP
// verbatim: an empty HostIP (all interfaces) stays empty and a specific HostIP
// is passed through unchanged.
func TestBuildCreatePayloadPreservesExplicitPortMappingHostIP(t *testing.T) {
	d := &DockerBackend{}
	p := d.buildCreatePayload(CreateRequest{
		Ports: []PortMapping{
			{HostIP: "", HostPort: "9090", ContainerPort: "9090"},
			{HostIP: "192.0.2.10", HostPort: "9191", ContainerPort: "9191"},
		},
	}, "", 0, false)

	allInterfaces := p.HostConfig.PortBindings["9090/tcp"]
	if len(allInterfaces) != 1 || allInterfaces[0].HostIP != "" || allInterfaces[0].HostPort != "9090" {
		t.Errorf("explicit mapping with empty HostIP changed: %v", allInterfaces)
	}
	specific := p.HostConfig.PortBindings["9191/tcp"]
	if len(specific) != 1 || specific[0].HostIP != "192.0.2.10" || specific[0].HostPort != "9191" {
		t.Errorf("explicit mapping with specific HostIP changed: %v", specific)
	}
}

// TestDockerWriteFileCreatesMissingParentDir pins the G4 fix: Docker's
// archive upload 404s when the parent directory does not exist yet (first
// write of e.g. /root/.qwen/settings.json into a fresh worker container —
// field-verified on the Pi embedded stack, 2026-10-11). The backend must
// mkdir -p the parent BEFORE the archive PUT.
func TestDockerWriteFileCreatesMissingParentDir(t *testing.T) {
	var events []string
	var execCmds [][]string
	var projectedName string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /containers/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Cmd []string `json:"Cmd"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode exec payload: %v", err)
		}
		execCmds = append(execCmds, payload.Cmd)
		events = append(events, "exec:"+strings.Join(payload.Cmd, " "))
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "exec-id"})
	})
	mux.HandleFunc("POST /exec/{id}/start", func(w http.ResponseWriter, _ *http.Request) {
		events = append(events, "start-exec")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /exec/{id}/json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"Running": false, "ExitCode": 0})
	})
	mux.HandleFunc("PUT /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		events = append(events, "archive-put")
		tr := tar.NewReader(r.Body)
		hdr, err := tr.Next()
		if err != nil {
			t.Fatalf("read archive header: %v", err)
		}
		projectedName = hdr.Name
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)

	if err := b.WriteFile(context.Background(), "alice", "/root/.qwen/settings.json", `{"a":1}`); err != nil {
		t.Fatalf("WriteFile with fresh parent dir failed: %v", err)
	}
	// mkdir -p must come before the archive PUT, and the PUT must then
	// carry only the leaf file.
	wantMkdir := []string{"mkdir", "-p", "/root/.qwen"}
	if len(execCmds) < 1 || !slicesEqual(execCmds[0], wantMkdir) {
		t.Fatalf("exec cmds=%v, want first %v", execCmds, wantMkdir)
	}
	idxMkdir, idxPut := -1, -1
	for i, e := range events {
		if idxMkdir == -1 && strings.HasPrefix(e, "exec:") {
			idxMkdir = i
		}
		if e == "archive-put" {
			idxPut = i
		}
	}
	if idxMkdir == -1 || idxPut == -1 || idxMkdir > idxPut {
		t.Fatalf("events=%v, want mkdir before archive-put", events)
	}
	if projectedName != "settings.json.next" {
		t.Fatalf("projected name=%q, want settings.json.next", projectedName)
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestCodexDockerRetainsNativeSandboxNamespaceSupport(t *testing.T) {
	d := &DockerBackend{}
	for _, runtime := range []string{RuntimeCodex, RuntimeOpenClaw, RuntimeHermes, RuntimeQwenPaw, RuntimeDeepSeekHarness, RuntimeOpenHuman} {
		p := d.buildCreatePayload(CreateRequest{Runtime: runtime}, "", 0, false)
		var options []string
		if p.HostConfig != nil {
			options = p.HostConfig.SecurityOpt
		}
		if got := containsString(options, "seccomp=unconfined"); got != (runtime == RuntimeCodex) {
			t.Fatalf("runtime %s: nested native sandbox namespace support=%v", runtime, got)
		}
	}
}

func TestDockerSelectsBubblewrapByImage(t *testing.T) {
	for _, tc := range []struct {
		name, runtime, label                      string
		prepared, trusted, helper, probe, profile bool
	}{
		{"named runtime with capability", RuntimeCodex, "1", true, true, false, false, true},
		{"another runtime with identical capability", "example-harness", "1", true, true, false, false, true},
		{"negative marker wins over runtime", RuntimeCodex, "0", true, true, true, false, false},
		{"legacy image with helper", RuntimeHermes, "", true, true, true, true, true},
		{"legacy image without helper", RuntimeCodex, "", true, true, false, true, false},
		{"untrusted image cannot select profile", RuntimeHermes, "1", true, false, true, false, false},
		{"host without policy", RuntimeCodex, "1", false, true, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probed, cleaned, created bool
			mux := http.NewServeMux()
			mux.HandleFunc("GET /images/", func(w http.ResponseWriter, r *http.Request) {
				labels := map[string]string{}
				if tc.label != "" {
					labels["io.agentteams.harness.bwrap"] = tc.label
				}
				json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:123", "Config": map[string]any{"Labels": labels}})
			})
			mux.HandleFunc("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
				var p dockerCreatePayload
				if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
					t.Error(err)
				}
				w.WriteHeader(http.StatusCreated)
				if r.URL.Query().Get("name") == "" {
					if p.Image != "sha256:123" || p.HostConfig == nil || p.HostConfig.NetworkMode != "none" {
						t.Errorf("unexpected probe: %+v", p)
					}
					json.NewEncoder(w).Encode(map[string]string{"Id": "probe"})
					return
				}
				created = true
				var opts []string
				if p.HostConfig != nil {
					opts = p.HostConfig.SecurityOpt
				}
				if containsString(opts, "apparmor=agentteams-bwrap") != tc.profile {
					t.Errorf("options=%v", opts)
				}
				if tc.profile && p.Image != "sha256:123" {
					t.Errorf("expected inspected image, got %s", p.Image)
				}
				json.NewEncoder(w).Encode(map[string]string{"Id": "member"})
			})
			mux.HandleFunc("HEAD /containers/probe/archive", func(w http.ResponseWriter, r *http.Request) {
				probed = true
				if r.URL.Query().Get("path") != "/usr/bin/bwrap" {
					t.Error(r.URL)
				}
				if !tc.helper {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("X-Docker-Container-Path-Stat", "eyJtb2RlIjo0OTN9")
			})
			mux.HandleFunc("DELETE /containers/probe", func(w http.ResponseWriter, r *http.Request) {
				cleaned = true
				if r.URL.Query().Get("v") != "true" {
					t.Error("anonymous volumes must be removed")
				}
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("POST /containers/member/start", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
			srv := httptest.NewServer(mux)
			defer srv.Close()
			image := "registry.test/example:release"
			cfg := DockerConfig{BubblewrapAppArmorReady: tc.prepared}
			if tc.trusted {
				cfg.HermesWorkerImage = image
			}
			d := NewDockerBackend(cfg, "test-")
			d.client = &http.Client{Transport: &testTransport{serverURL: srv.URL}}
			_, err := d.Create(context.Background(), CreateRequest{Name: "example", Runtime: tc.runtime, Image: image})
			if err != nil || !created || probed != tc.probe || cleaned != tc.probe {
				t.Fatalf("create=%t probe=%t cleanup=%t err=%v", created, probed, cleaned, err)
			}
		})
	}
}

func TestDockerCreateKeepsConfiguredTagOnPullFailure(t *testing.T) {
	const image = "registry.example:5000/worker:v2"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /images/json", func(w http.ResponseWriter, _ *http.Request) {
		t.Error("must not choose a different local tag")
		_, _ = io.WriteString(w, `[{"RepoTags":["registry.example:5000/worker:v1"]}]`)
	})
	mux.HandleFunc("POST /images/create", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("fromImage"); got != image {
			t.Errorf("pulled %q, want %q", got, image)
		}
		http.Error(w, "private registry details", http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)
	b.config.CodexWorkerImage = image
	for _, override := range []string{"", image} {
		_, err := b.Create(t.Context(), CreateRequest{Name: "worker", Runtime: RuntimeCodex, Image: override})
		if err == nil || !strings.Contains(err.Error(), image) || !strings.Contains(err.Error(), "404") || strings.Contains(err.Error(), "private registry details") {
			t.Fatalf("expected sanitized pull failure for %s, got %v", image, err)
		}
	}
}

func TestAntigravityWorkerKeepsToolsSeparateFromLogin(t *testing.T) {
	captured := captureCreateImagesServer(t, http.StatusCreated)
	defer captured.srv.Close()
	d := newTestDockerBackend(t, captured.srv.URL)
	d.config.AntigravityImage = "trusted:local"
	member := &v1beta1.Worker{}
	member.UID = "worker-a"
	req := CreateRequest{Name: "dev", Runtime: RuntimeAntigravity, Owner: member,
		Labels: map[string]string{v1beta1.LabelWorker: "dev"}}
	for i := 0; i < 2; i++ {
		if _, err := d.Create(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	for i, binds := range captured.binds {
		if len(binds) != 2 || binds[0] != nativeVolume(RuntimeAntigravity, "worker-a")+":/var/lib/antigravity" ||
			!strings.HasSuffix(binds[1], "-volume:/opt/agent-data") || binds[1] != captured.binds[0][1] {
			t.Fatalf("unexpected mounts on replacement %d: %v", i, binds)
		}
	}
	member.UID = "worker-b"
	if _, err := d.Create(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if captured.binds[2][1] == captured.binds[0][1] {
		t.Fatal("new UID inherited project volume")
	}
	req.Labels = nil
	if _, err := d.Create(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(captured.binds[3]) != 1 {
		t.Fatal("worker tools mounted without worker label")
	}
}

func TestAntigravityProjectExecutionDefaults(t *testing.T) {
	for _, tc := range []struct {
		name, role                     string
		label, capable, apparmor, want bool
	}{
		{"worker", "worker", true, true, true, true},
		{"standalone", "standalone", true, true, false, true},
		{"legacy worker", "", true, true, false, true},
		{"old image", "worker", true, false, true, false},
		{"leader", "team_leader", true, true, true, false},
		{"manager", "manager", false, true, true, false},
		{"missing worker label", "worker", false, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captured := captureCreateImagesServer(t, http.StatusCreated)
			defer captured.srv.Close()
			if tc.capable {
				captured.imageLabels = map[string]string{"io.agentteams.harness.bwrap": "1"}
			}
			d := newTestDockerBackend(t, captured.srv.URL)
			d.config.AntigravityImage = "trusted:local"
			d.config.BubblewrapAppArmorReady = tc.apparmor
			member := &v1beta1.Worker{}
			member.UID = "new-worker"
			req := CreateRequest{Name: "dev", Runtime: RuntimeAntigravity, Owner: member, Env: map[string]string{"AGENTTEAMS_AGENT_ROLE": tc.role}}
			if tc.label {
				req.Labels = map[string]string{v1beta1.LabelWorker: "dev"}
			}
			if !tc.want {
				req.Env["AGENTTEAMS_AGY_PROJECT_EXEC"] = "1"
			}
			if _, err := d.Create(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			body := captured.payloads[len(captured.payloads)-1]
			opts := body.HostConfig.SecurityOpt
			if slices.Contains(body.Env, "AGENTTEAMS_AGY_PROJECT_EXEC=1") != tc.want ||
				slices.Contains(opts, "apparmor=agentteams-bwrap") != (tc.want && tc.apparmor) ||
				(tc.want && body.Image != "sha256-x") {
				t.Fatal("unexpected project policy")
			}
			found := false
			for _, opt := range opts {
				profile, ok := strings.CutPrefix(opt, "seccomp=")
				if !ok {
					continue
				}
				found = true
				type syscallRule struct {
					Names  []string
					Action string
				}
				var policy struct {
					DefaultAction string
					Syscalls      []syscallRule
				}
				if err := json.Unmarshal([]byte(profile), &policy); err != nil || policy.DefaultAction != "SCMP_ACT_ERRNO" {
					t.Fatal("expected default-deny profile")
				}
				for _, name := range []string{"mount", "umount2", "unshare", "pivot_root", "setns", "clone"} {
					if !slices.ContainsFunc(policy.Syscalls, func(rule syscallRule) bool {
						return rule.Action == "SCMP_ACT_ALLOW" && slices.Contains(rule.Names, name)
					}) {
						t.Fatal("missing Bubblewrap syscall", name)
					}
				}
			}
			if found != tc.want {
				t.Fatal("unexpected seccomp selection")
			}
			req.Volumes = []VolumeMount{{HostPath: "foreign", ContainerPath: "/opt/agent-data/tools"}}
			if _, err := d.Create(context.Background(), req); err == nil {
				t.Fatal("foreign tools mount accepted")
			}
		})
	}
}
