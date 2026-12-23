package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type avatarTokenStub struct {
	mu    sync.Mutex
	token string
	err   error
	calls []string
}

func (s *avatarTokenStub) AgentMatrixToken(_ context.Context, kind, name string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, kind+":"+name)
	return s.token, s.err
}

type avatarMatrixCapture struct {
	uploads       int
	profilePaths  []string
	profileBodies []string
	authHeaders   []string
}

func newAvatarMatrixServer(t *testing.T) (*httptest.Server, *avatarMatrixCapture) {
	t.Helper()
	capture := &avatarMatrixCapture{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		capture.authHeaders = append(capture.authHeaders, r.Header.Get("Authorization"))
		switch {
		case strings.HasPrefix(r.URL.Path, "/_matrix/media/v3/upload"):
			capture.uploads++
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"content_uri":"mxc://matrix.example.test/worker-avatar"}`)
		case strings.HasPrefix(r.URL.Path, "/_matrix/client/v3/profile/") && strings.HasSuffix(r.URL.Path, "/avatar_url"):
			capture.profilePaths = append(capture.profilePaths, r.URL.Path)
			data, _ := io.ReadAll(r.Body)
			capture.profileBodies = append(capture.profileBodies, string(data))
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, capture
}

func avatarTestPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 0x12, G: 0x34, B: 0x56, A: 0xff})
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode test PNG: %v", err)
	}
	return buf.Bytes()
}

func avatarTestWorker(name, team string) *v1beta1.Worker {
	annotations := map[string]string{}
	if team != "" {
		annotations[v1beta1.AnnotationWorkerTeamName] = team
	}
	return &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Annotations: annotations},
		Status:     v1beta1.WorkerStatus{MatrixUserID: "@" + name + ":matrix.example.test"},
	}
}

func newAvatarTestHandler(t *testing.T, workers []*v1beta1.Worker, teams []*v1beta1.Team, matrixURL string, tokens avatarTokenProvider) (*workerAvatarHandler, *ossfake.Memory) {
	t.Helper()
	builder := fake.NewClientBuilder().WithScheme(newServerTestScheme(t))
	for _, worker := range workers {
		builder = builder.WithObjects(worker)
	}
	for _, team := range teams {
		builder = builder.WithObjects(team)
	}
	store := ossfake.NewMemory()
	return newWorkerAvatarHandler(builder.Build(), "default", store, matrixURL, tokens), store
}

func avatarRequest(method, name string) *http.Request {
	r := httptest.NewRequest(method, "/api/v1/workers/"+name+"/avatar", nil)
	r.SetPathValue("name", name)
	return r
}

func withAvatarCaller(r *http.Request, caller *authpkg.CallerIdentity) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), authpkg.CallerKeyForTest(), caller))
}

func decodeAvatarPut(t *testing.T, rec *httptest.ResponseRecorder) avatarPutResponse {
	t.Helper()
	var response avatarPutResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode avatar response: %v body=%s", err, rec.Body.String())
	}
	return response
}

func TestWorkerAvatarPutStoresAndMirrorsToMatrix(t *testing.T) {
	matrixServer, capture := newAvatarMatrixServer(t)
	tokens := &avatarTokenStub{token: "worker-token"}
	worker := avatarTestWorker("worker-a", "")
	h, store := newAvatarTestHandler(t, []*v1beta1.Worker{worker}, nil, matrixServer.URL, tokens)
	image := avatarTestPNG(t)

	r := avatarRequest(http.MethodPut, "worker-a")
	r.Body = io.NopCloser(bytes.NewReader(image))
	rec := httptest.NewRecorder()
	h.PutWorker(rec, r)

	if rec.Code != http.StatusOK {
		t.Fatalf("PUT avatar status = %d body=%s", rec.Code, rec.Body.String())
	}
	response := decodeAvatarPut(t, rec)
	if !response.OK || !response.MatrixSynced || response.MatrixError != "" {
		t.Fatalf("PUT avatar response = %+v", response)
	}
	if response.ContentType != "image/png" || response.Size != len(image) {
		t.Fatalf("PUT avatar content = %+v", response)
	}
	if !strings.HasSuffix(response.AvatarURL, "/api/v1/workers/worker-a/avatar?v="+response.Version) {
		t.Fatalf("avatarUrl = %q", response.AvatarURL)
	}
	stored, err := store.GetObject(context.Background(), avatarKey("worker-a"))
	if err != nil || !bytes.Equal(stored, image) {
		t.Fatalf("stored avatar = %v err=%v", stored != nil, err)
	}
	if len(tokens.calls) != 1 || tokens.calls[0] != "worker:worker-a" {
		t.Fatalf("token calls = %v", tokens.calls)
	}
	if capture.uploads != 1 {
		t.Fatalf("matrix uploads = %d", capture.uploads)
	}
	if len(capture.profilePaths) != 1 || !strings.Contains(capture.profilePaths[0], "@worker-a:matrix.example.test") {
		t.Fatalf("profile paths = %v", capture.profilePaths)
	}
	if len(capture.profileBodies) != 1 || !strings.Contains(capture.profileBodies[0], "mxc://matrix.example.test/worker-avatar") {
		t.Fatalf("profile bodies = %v", capture.profileBodies)
	}
	for _, auth := range capture.authHeaders {
		if auth != "Bearer worker-token" {
			t.Fatalf("matrix auth header = %q", auth)
		}
	}
}

func TestWorkerAvatarGetServesImageAndETag(t *testing.T) {
	matrixServer, _ := newAvatarMatrixServer(t)
	worker := avatarTestWorker("worker-a", "")
	h, _ := newAvatarTestHandler(t, []*v1beta1.Worker{worker}, nil, matrixServer.URL, &avatarTokenStub{})
	image := avatarTestPNG(t)
	if err := h.oss.PutObject(context.Background(), avatarKey("worker-a"), image); err != nil {
		t.Fatalf("seed avatar: %v", err)
	}

	rec := httptest.NewRecorder()
	h.GetWorker(rec, avatarRequest(http.MethodGet, "worker-a"))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET avatar status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "image/png" {
		t.Fatalf("Content-Type = %q", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), image) {
		t.Fatal("GET avatar body changed")
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}
	cachedReq := avatarRequest(http.MethodGet, "worker-a")
	cachedReq.Header.Set("If-None-Match", etag)
	cachedRec := httptest.NewRecorder()
	h.GetWorker(cachedRec, cachedReq)
	if cachedRec.Code != http.StatusNotModified {
		t.Fatalf("conditional GET status = %d", cachedRec.Code)
	}
}

func TestWorkerAvatarMissingAndInvalidUploads(t *testing.T) {
	matrixServer, _ := newAvatarMatrixServer(t)
	worker := avatarTestWorker("worker-a", "")
	h, store := newAvatarTestHandler(t, []*v1beta1.Worker{worker}, nil, matrixServer.URL, &avatarTokenStub{})

	missing := httptest.NewRecorder()
	h.GetWorker(missing, avatarRequest(http.MethodGet, "worker-a"))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing avatar status = %d", missing.Code)
	}

	invalid := avatarRequest(http.MethodPut, "worker-a")
	invalid.Body = io.NopCloser(strings.NewReader(`{"not":"an image"}`))
	invalidRec := httptest.NewRecorder()
	h.PutWorker(invalidRec, invalid)
	if invalidRec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("invalid upload status = %d", invalidRec.Code)
	}
	if _, err := store.GetObject(context.Background(), avatarKey("worker-a")); err == nil {
		t.Fatal("invalid upload was stored")
	}

	oversized := avatarRequest(http.MethodPut, "worker-a")
	oversized.Body = io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{'x'}, avatarMaxBytes+1)))
	oversizedRec := httptest.NewRecorder()
	h.PutWorker(oversizedRec, oversized)
	if oversizedRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload status = %d", oversizedRec.Code)
	}
}

func TestWorkerAvatarMatrixSyncFailureStillStores(t *testing.T) {
	matrixServer, _ := newAvatarMatrixServer(t)
	tokens := &avatarTokenStub{err: fmt.Errorf("credentials unavailable")}
	worker := avatarTestWorker("worker-a", "")
	h, store := newAvatarTestHandler(t, []*v1beta1.Worker{worker}, nil, matrixServer.URL, tokens)
	image := avatarTestPNG(t)
	r := avatarRequest(http.MethodPut, "worker-a")
	r.Body = io.NopCloser(bytes.NewReader(image))
	rec := httptest.NewRecorder()
	h.PutWorker(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status = %d body=%s", rec.Code, rec.Body.String())
	}
	response := decodeAvatarPut(t, rec)
	if !response.OK || response.MatrixSynced || response.MatrixError == "" {
		t.Fatalf("response = %+v", response)
	}
	if stored, err := store.GetObject(context.Background(), avatarKey("worker-a")); err != nil || !bytes.Equal(stored, image) {
		t.Fatalf("stored avatar lost on Matrix failure: err=%v", err)
	}
}

func TestWorkerAvatarPutAllowsL2TeamOwnerAndRejectsOutOfScope(t *testing.T) {
	matrixServer, _ := newAvatarMatrixServer(t)
	member := avatarTestWorker("worker-a", "team-a")
	outsider := avatarTestWorker("worker-b", "team-b")
	teamA := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "default"},
		Spec:       v1beta1.TeamSpec{WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "worker-a", Role: "worker"}}},
	}
	teamB := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-b", Namespace: "default"},
		Spec:       v1beta1.TeamSpec{WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "worker-b", Role: "worker"}}},
	}
	h, store := newAvatarTestHandler(t, []*v1beta1.Worker{member, outsider}, []*v1beta1.Team{teamA, teamB}, matrixServer.URL, &avatarTokenStub{token: "worker-token"})
	image := avatarTestPNG(t)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, HumanPermissionLevel: 2, Teams: []string{"team-a"}}

	allowed := avatarRequest(http.MethodPut, "worker-a")
	allowed.Body = io.NopCloser(bytes.NewReader(image))
	allowed = withAvatarCaller(allowed, caller)
	allowedRec := httptest.NewRecorder()
	h.PutWorker(allowedRec, allowed)
	if allowedRec.Code != http.StatusOK {
		t.Fatalf("in-scope L2 PUT status = %d body=%s", allowedRec.Code, allowedRec.Body.String())
	}
	if stored, err := store.GetObject(context.Background(), avatarKey("worker-a")); err != nil || !bytes.Equal(stored, image) {
		t.Fatalf("in-scope L2 avatar not stored: err=%v", err)
	}

	denied := avatarRequest(http.MethodPut, "worker-b")
	denied.Body = io.NopCloser(bytes.NewReader(image))
	denied = withAvatarCaller(denied, caller)
	deniedRec := httptest.NewRecorder()
	h.PutWorker(deniedRec, denied)
	if deniedRec.Code != http.StatusNotFound {
		t.Fatalf("out-of-scope L2 PUT status = %d", deniedRec.Code)
	}
	if _, err := store.GetObject(context.Background(), avatarKey("worker-b")); err == nil {
		t.Fatal("out-of-scope upload was stored")
	}

	// A team leader / worker role and read-only L3 humans cannot write.
	for _, forbiddenCaller := range []*authpkg.CallerIdentity{
		{Role: authpkg.RoleTeamLeader, Team: "team-a"},
		{Role: authpkg.RoleHuman, HumanPermissionLevel: 3, AccessibleWorkers: []string{"worker-a"}},
	} {
		request := avatarRequest(http.MethodPut, "worker-a")
		request.Body = io.NopCloser(bytes.NewReader(image))
		request = withAvatarCaller(request, forbiddenCaller)
		rec := httptest.NewRecorder()
		h.PutWorker(rec, request)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("forbidden caller %s PUT status = %d", forbiddenCaller.Role+"/"+fmt.Sprint(forbiddenCaller.HumanPermissionLevel), rec.Code)
		}
	}
}

func TestWorkerAvatarGetRespectsTeamScope(t *testing.T) {
	matrixServer, _ := newAvatarMatrixServer(t)
	member := avatarTestWorker("worker-a", "team-a")
	outsider := avatarTestWorker("worker-b", "team-b")
	teamA := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "default"},
		Spec:       v1beta1.TeamSpec{WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "worker-a", Role: "worker"}}},
	}
	h, _ := newAvatarTestHandler(t, []*v1beta1.Worker{member, outsider}, []*v1beta1.Team{teamA}, matrixServer.URL, &avatarTokenStub{})
	image := avatarTestPNG(t)
	for _, name := range []string{"worker-a", "worker-b"} {
		if err := h.oss.PutObject(context.Background(), avatarKey(name), image); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, HumanPermissionLevel: 2, Teams: []string{"team-a"}}

	allowed := httptest.NewRecorder()
	h.GetWorker(allowed, withAvatarCaller(avatarRequest(http.MethodGet, "worker-a"), caller))
	if allowed.Code != http.StatusOK {
		t.Fatalf("in-scope GET status = %d body=%s", allowed.Code, allowed.Body.String())
	}
	denied := httptest.NewRecorder()
	h.GetWorker(denied, withAvatarCaller(avatarRequest(http.MethodGet, "worker-b"), caller))
	if denied.Code != http.StatusNotFound {
		t.Fatalf("out-of-scope GET status = %d", denied.Code)
	}
}

func TestWorkerAvatarDeleteRemovesStoredImageAndIsIdempotent(t *testing.T) {
	matrixServer, _ := newAvatarMatrixServer(t)
	member := avatarTestWorker("worker-a", "team-a")
	outsider := avatarTestWorker("worker-b", "team-b")
	teamA := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "default"},
		Spec:       v1beta1.TeamSpec{WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "worker-a", Role: "worker"}}},
	}
	teamB := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-b", Namespace: "default"},
		Spec:       v1beta1.TeamSpec{WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "worker-b", Role: "worker"}}},
	}
	h, store := newAvatarTestHandler(t, []*v1beta1.Worker{member, outsider}, []*v1beta1.Team{teamA, teamB}, matrixServer.URL, &avatarTokenStub{})
	image := avatarTestPNG(t)
	for _, name := range []string{"worker-a", "worker-b"} {
		if err := store.PutObject(context.Background(), avatarKey(name), image); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}

	// Admin deletes worker-a; a second delete of the now-unset avatar is a
	// no-op success, and a GET afterwards reports "avatar not set".
	del := httptest.NewRecorder()
	h.DeleteWorker(del, withAvatarCaller(avatarRequest(http.MethodDelete, "worker-a"), admin))
	if del.Code != http.StatusNoContent {
		t.Fatalf("admin DELETE status = %d body=%s", del.Code, del.Body.String())
	}
	if _, err := store.GetObject(context.Background(), avatarKey("worker-a")); err == nil {
		t.Fatal("avatar still stored after DELETE")
	}
	delAgain := httptest.NewRecorder()
	h.DeleteWorker(delAgain, withAvatarCaller(avatarRequest(http.MethodDelete, "worker-a"), admin))
	if delAgain.Code != http.StatusNoContent {
		t.Fatalf("idempotent DELETE status = %d", delAgain.Code)
	}
	get := httptest.NewRecorder()
	h.GetWorker(get, withAvatarCaller(avatarRequest(http.MethodGet, "worker-a"), admin))
	if get.Code != http.StatusNotFound {
		t.Fatalf("GET after DELETE status = %d", get.Code)
	}

	// An L2 owner may delete their own team's Worker avatar but not an
	// out-of-scope one (hidden as 404, object untouched).
	owner := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, HumanPermissionLevel: 2, Teams: []string{"team-a"}}
	denied := httptest.NewRecorder()
	h.DeleteWorker(denied, withAvatarCaller(avatarRequest(http.MethodDelete, "worker-b"), owner))
	if denied.Code != http.StatusNotFound {
		t.Fatalf("out-of-scope DELETE status = %d", denied.Code)
	}
	if _, err := store.GetObject(context.Background(), avatarKey("worker-b")); err != nil {
		t.Fatalf("out-of-scope DELETE removed the object: %v", err)
	}

	// Team leaders and read-only L3 humans cannot delete.
	for _, forbiddenCaller := range []*authpkg.CallerIdentity{
		{Role: authpkg.RoleTeamLeader, Team: "team-a"},
		{Role: authpkg.RoleHuman, HumanPermissionLevel: 3, AccessibleWorkers: []string{"worker-b"}},
	} {
		rec := httptest.NewRecorder()
		h.DeleteWorker(rec, withAvatarCaller(avatarRequest(http.MethodDelete, "worker-b"), forbiddenCaller))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("forbidden caller DELETE status = %d", rec.Code)
		}
	}
}
