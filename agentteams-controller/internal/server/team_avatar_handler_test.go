package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func avatarTestTeam(name string) *v1beta1.Team {
	return &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       v1beta1.TeamSpec{TeamName: name},
	}
}

func newTeamAvatarTestHandler(t *testing.T, teams []*v1beta1.Team) (*teamAvatarHandler, *ossfake.Memory) {
	t.Helper()
	builder := fake.NewClientBuilder().WithScheme(newServerTestScheme(t))
	for _, team := range teams {
		builder = builder.WithObjects(team)
	}
	store := ossfake.NewMemory()
	return newTeamAvatarHandler(builder.Build(), "default", store, "", nil), store
}

func teamAvatarRequest(method, name string) *http.Request {
	r := httptest.NewRequest(method, "/api/v1/teams/"+name+"/avatar", nil)
	r.SetPathValue("name", name)
	return r
}

func TestTeamAvatarPutStoresAndServesImageAndETag(t *testing.T) {
	h, _ := newTeamAvatarTestHandler(t, []*v1beta1.Team{avatarTestTeam("alpha")})
	image := avatarTestPNG(t)
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}

	put := teamAvatarRequest(http.MethodPut, "alpha")
	put.Body = io.NopCloser(bytes.NewReader(image))
	put = withAvatarCaller(put, admin)
	rec := httptest.NewRecorder()
	h.PutTeam(rec, put)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT team avatar status = %d body=%s", rec.Code, rec.Body.String())
	}
	response := decodeAvatarPut(t, rec)
	if response.Version == "" || response.Size != len(image) || response.ContentType != "image/png" {
		t.Fatalf("PUT response = %+v", response)
	}
	if want := "/api/v1/teams/alpha/avatar?v=" + response.Version; response.AvatarURL != want {
		t.Fatalf("avatarUrl = %q, want %q", response.AvatarURL, want)
	}

	get := teamAvatarRequest(http.MethodGet, "alpha")
	get = withAvatarCaller(get, admin)
	rec = httptest.NewRecorder()
	h.GetTeam(rec, get)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET team avatar status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.Bytes(); !bytes.Equal(got, image) {
		t.Fatalf("GET body is not the stored image")
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("GET team avatar has no ETag")
	}
	notModified := teamAvatarRequest(http.MethodGet, "alpha")
	notModified.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	h.GetTeam(rec, withAvatarCaller(notModified, admin))
	if rec.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", rec.Code)
	}
}

func TestTeamAvatarGetRespectsTeamScope(t *testing.T) {
	h, _ := newTeamAvatarTestHandler(t, []*v1beta1.Team{avatarTestTeam("alpha")})
	image := avatarTestPNG(t)
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	put := teamAvatarRequest(http.MethodPut, "alpha")
	put.Body = io.NopCloser(bytes.NewReader(image))
	h.PutTeam(httptest.NewRecorder(), withAvatarCaller(put, admin))

	cases := []struct {
		name   string
		caller *authpkg.CallerIdentity
		want   int
	}{
		{"leader in team", &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Team: "alpha", Username: "lead-a"}, http.StatusOK},
		{"L2 owner", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, HumanPermissionLevel: 2, Teams: []string{"alpha"}, Username: "owner-a"}, http.StatusOK},
		{"L2 other team", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, HumanPermissionLevel: 2, Teams: []string{"beta"}, Username: "owner-b"}, http.StatusNotFound},
		{"worker", &authpkg.CallerIdentity{Role: authpkg.RoleWorker, WorkerName: "worker-a"}, http.StatusOK},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.GetTeam(rec, withAvatarCaller(teamAvatarRequest(http.MethodGet, "alpha"), tc.caller))
		if rec.Code != tc.want {
			t.Fatalf("%s: GET team avatar status = %d, want %d (body=%s)", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}
}

func TestTeamAvatarPutAllowsL2TeamOwnerAndRejectsOutOfScope(t *testing.T) {
	h, _ := newTeamAvatarTestHandler(t, []*v1beta1.Team{avatarTestTeam("alpha")})
	image := avatarTestPNG(t)
	cases := []struct {
		name   string
		caller *authpkg.CallerIdentity
		want   int
	}{
		{"admin", &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}, http.StatusOK},
		{"L2 owner", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, HumanPermissionLevel: 2, Teams: []string{"alpha"}, Username: "owner-a"}, http.StatusOK},
		{"L2 other team", &authpkg.CallerIdentity{Role: authpkg.RoleHuman, HumanPermissionLevel: 2, Teams: []string{"beta"}, Username: "owner-b"}, http.StatusNotFound},
		{"team leader", &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Team: "alpha", Username: "lead-a"}, http.StatusForbidden},
		{"worker", &authpkg.CallerIdentity{Role: authpkg.RoleWorker, WorkerName: "worker-a"}, http.StatusForbidden},
	}
	for _, tc := range cases {
		r := teamAvatarRequest(http.MethodPut, "alpha")
		r.Body = io.NopCloser(bytes.NewReader(image))
		rec := httptest.NewRecorder()
		h.PutTeam(rec, withAvatarCaller(r, tc.caller))
		if rec.Code != tc.want {
			t.Fatalf("%s: PUT team avatar status = %d, want %d (body=%s)", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}
}

func TestTeamAvatarValidation(t *testing.T) {
	h, _ := newTeamAvatarTestHandler(t, []*v1beta1.Team{avatarTestTeam("alpha")})
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}

	missing := httptest.NewRecorder()
	h.GetTeam(missing, withAvatarCaller(teamAvatarRequest(http.MethodGet, "ghost"), admin))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("GET unset/unknown team avatar status = %d, want 404", missing.Code)
	}

	r := teamAvatarRequest(http.MethodPut, "alpha")
	r.Body = io.NopCloser(bytes.NewReader([]byte("not an image")))
	rec := httptest.NewRecorder()
	h.PutTeam(rec, withAvatarCaller(r, admin))
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("PUT non-image status = %d, want 415", rec.Code)
	}
}

func TestTeamAvatarDeleteRemovesStoredImageAndIsIdempotent(t *testing.T) {
	h, store := newTeamAvatarTestHandler(t, []*v1beta1.Team{avatarTestTeam("alpha"), avatarTestTeam("beta")})
	image := avatarTestPNG(t)
	for _, name := range []string{"alpha", "beta"} {
		if err := store.PutObject(context.Background(), teamAvatarKey(name), image); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}

	del := httptest.NewRecorder()
	h.DeleteTeam(del, withAvatarCaller(teamAvatarRequest(http.MethodDelete, "alpha"), admin))
	if del.Code != http.StatusOK {
		t.Fatalf("admin DELETE status = %d body=%s", del.Code, del.Body.String())
	}
	if body := decodeTeamAvatarDelete(t, del); !body.OK || body.MatrixSynced || body.MatrixError == "" {
		t.Fatalf("DELETE response without Matrix = %+v", body)
	}
	if _, err := store.GetObject(context.Background(), teamAvatarKey("alpha")); err == nil {
		t.Fatal("team avatar still stored after DELETE")
	}
	delAgain := httptest.NewRecorder()
	h.DeleteTeam(delAgain, withAvatarCaller(teamAvatarRequest(http.MethodDelete, "alpha"), admin))
	if delAgain.Code != http.StatusOK {
		t.Fatalf("idempotent DELETE status = %d", delAgain.Code)
	}
	get := httptest.NewRecorder()
	h.GetTeam(get, withAvatarCaller(teamAvatarRequest(http.MethodGet, "alpha"), admin))
	if get.Code != http.StatusNotFound {
		t.Fatalf("GET after DELETE status = %d", get.Code)
	}

	// An L2 owner may delete their own Team avatar but not another Team's
	// (hidden as 404, object untouched).
	owner := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, HumanPermissionLevel: 2, Teams: []string{"alpha"}}
	denied := httptest.NewRecorder()
	h.DeleteTeam(denied, withAvatarCaller(teamAvatarRequest(http.MethodDelete, "beta"), owner))
	if denied.Code != http.StatusNotFound {
		t.Fatalf("out-of-scope DELETE status = %d", denied.Code)
	}
	if _, err := store.GetObject(context.Background(), teamAvatarKey("beta")); err != nil {
		t.Fatalf("out-of-scope DELETE removed the object: %v", err)
	}

	// Team leaders and read-only L3 humans cannot delete.
	for _, forbiddenCaller := range []*authpkg.CallerIdentity{
		{Role: authpkg.RoleTeamLeader, Team: "beta"},
		{Role: authpkg.RoleHuman, HumanPermissionLevel: 3, Teams: []string{"beta"}},
	} {
		rec := httptest.NewRecorder()
		h.DeleteTeam(rec, withAvatarCaller(teamAvatarRequest(http.MethodDelete, "beta"), forbiddenCaller))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("forbidden caller DELETE status = %d", rec.Code)
		}
	}
}

// teamAvatarMatrix captures the room state events written for Team avatars.
type teamAvatarMatrix struct {
	matrix.Client
	states   []teamRoomAvatarState
	token    string
	tokenErr error
	setErr   error
}

type teamRoomAvatarState struct {
	roomID    string
	eventType string
	stateKey  string
	content   map[string]any
	token     string
}

func (m *teamAvatarMatrix) ControllerAdminToken(context.Context) (string, error) {
	if m.tokenErr != nil {
		return "", m.tokenErr
	}
	if m.token == "" {
		return "admin-token", nil
	}
	return m.token, nil
}

func (m *teamAvatarMatrix) SetRoomState(_ context.Context, roomID, eventType, stateKey string, content map[string]any, token string) error {
	if m.setErr != nil {
		return m.setErr
	}
	copied := map[string]any{}
	for k, v := range content {
		copied[k] = v
	}
	m.states = append(m.states, teamRoomAvatarState{roomID: roomID, eventType: eventType, stateKey: stateKey, content: copied, token: token})
	return nil
}

func teamAvatarWithRoom(name, roomID string) *v1beta1.Team {
	team := avatarTestTeam(name)
	team.Status.TeamRoomID = roomID
	return team
}

func newTeamAvatarMatrixTestHandler(t *testing.T, teams []*v1beta1.Team, matrixURL string, matrixClient matrix.Client) (*teamAvatarHandler, *ossfake.Memory) {
	t.Helper()
	builder := fake.NewClientBuilder().WithScheme(newServerTestScheme(t))
	for _, team := range teams {
		builder = builder.WithObjects(team)
	}
	store := ossfake.NewMemory()
	return newTeamAvatarHandler(builder.Build(), "default", store, matrixURL, matrixClient), store
}

func decodeTeamAvatarDelete(t *testing.T, rec *httptest.ResponseRecorder) avatarDeleteResponse {
	t.Helper()
	var body avatarDeleteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode DELETE response: %v (body=%s)", err, rec.Body.String())
	}
	return body
}

// A Team avatar write must upload the bytes to Matrix media and write the mxc
// URI into the Team main room's m.room.avatar state event; a reset must clear
// that state. Only the main room is touched.
func TestTeamAvatarPutReplaceResetSyncsMainRoomAvatar(t *testing.T) {
	matrixServer, capture := newAvatarMatrixServer(t)
	mainRoom := "!team-alpha:matrix.example.test"
	team := teamAvatarWithRoom("alpha", mainRoom)
	fake := &teamAvatarMatrix{}
	h, store := newTeamAvatarMatrixTestHandler(t, []*v1beta1.Team{team}, matrixServer.URL, fake)
	image := avatarTestPNG(t)
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}

	put := func() avatarPutResponse {
		t.Helper()
		r := teamAvatarRequest(http.MethodPut, "alpha")
		r.Body = io.NopCloser(bytes.NewReader(image))
		rec := httptest.NewRecorder()
		h.PutTeam(rec, withAvatarCaller(r, admin))
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT team avatar status = %d body=%s", rec.Code, rec.Body.String())
		}
		return decodeAvatarPut(t, rec)
	}

	set := put()
	if !set.MatrixSynced || set.MatrixError != "" {
		t.Fatalf("set sync = %+v", set)
	}
	replace := put()
	if !replace.MatrixSynced || replace.MatrixError != "" {
		t.Fatalf("replace sync = %+v", replace)
	}
	if capture.uploads != 2 {
		t.Fatalf("matrix uploads = %d, want 2 (set + replace)", capture.uploads)
	}
	if len(fake.states) != 2 {
		t.Fatalf("room state writes = %d, want 2", len(fake.states))
	}
	for i, state := range fake.states {
		if state.roomID != mainRoom || state.eventType != "m.room.avatar" || state.stateKey != "" {
			t.Fatalf("state[%d] = %+v", i, state)
		}
		if state.token != "admin-token" {
			t.Fatalf("state[%d] token = %q", i, state.token)
		}
		url, _ := state.content["url"].(string)
		if !strings.HasPrefix(url, "mxc://") {
			t.Fatalf("state[%d] content = %+v", i, state.content)
		}
	}

	del := httptest.NewRecorder()
	h.DeleteTeam(del, withAvatarCaller(teamAvatarRequest(http.MethodDelete, "alpha"), admin))
	if del.Code != http.StatusOK {
		t.Fatalf("DELETE team avatar status = %d body=%s", del.Code, del.Body.String())
	}
	body := decodeTeamAvatarDelete(t, del)
	if !body.OK || !body.MatrixSynced || body.MatrixError != "" {
		t.Fatalf("DELETE sync = %+v", body)
	}
	if len(fake.states) != 3 {
		t.Fatalf("room state writes after reset = %d, want 3", len(fake.states))
	}
	cleared := fake.states[2]
	if cleared.roomID != mainRoom || cleared.eventType != "m.room.avatar" || cleared.stateKey != "" {
		t.Fatalf("clear state = %+v", cleared)
	}
	if _, ok := cleared.content["url"]; ok {
		t.Fatalf("reset must clear the avatar url: %+v", cleared.content)
	}
	if _, err := store.GetObject(context.Background(), teamAvatarKey("alpha")); err == nil {
		t.Fatal("team avatar still stored after reset")
	}
}

// Matrix sync problems must not lose the stored avatar; they are reported via
// matrixSynced/matrixError so clients can prompt and retry.
func TestTeamAvatarMatrixSyncFailureStillStores(t *testing.T) {
	matrixServer, _ := newAvatarMatrixServer(t)
	team := teamAvatarWithRoom("alpha", "!team-alpha:matrix.example.test")
	fake := &teamAvatarMatrix{setErr: errors.New("M_FORBIDDEN: not allowed to set m.room.avatar")}
	h, store := newTeamAvatarMatrixTestHandler(t, []*v1beta1.Team{team}, matrixServer.URL, fake)
	image := avatarTestPNG(t)
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}

	r := teamAvatarRequest(http.MethodPut, "alpha")
	r.Body = io.NopCloser(bytes.NewReader(image))
	rec := httptest.NewRecorder()
	h.PutTeam(rec, withAvatarCaller(r, admin))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT team avatar status = %d body=%s", rec.Code, rec.Body.String())
	}
	put := decodeAvatarPut(t, rec)
	if !put.OK || put.MatrixSynced || put.MatrixError == "" {
		t.Fatalf("response = %+v", put)
	}
	if stored, err := store.GetObject(context.Background(), teamAvatarKey("alpha")); err != nil || !bytes.Equal(stored, image) {
		t.Fatalf("stored team avatar lost on Matrix failure: err=%v", err)
	}

	del := httptest.NewRecorder()
	h.DeleteTeam(del, withAvatarCaller(teamAvatarRequest(http.MethodDelete, "alpha"), admin))
	if del.Code != http.StatusOK {
		t.Fatalf("DELETE status = %d body=%s", del.Code, del.Body.String())
	}
	body := decodeTeamAvatarDelete(t, del)
	if !body.OK || body.MatrixSynced || body.MatrixError == "" {
		t.Fatalf("DELETE response = %+v", body)
	}
	if _, err := store.GetObject(context.Background(), teamAvatarKey("alpha")); err == nil {
		t.Fatal("team avatar still stored after DELETE")
	}
}

// A Team without a main room still stores the avatar and reports the missing
// room as the Matrix warning.
func TestTeamAvatarWithoutMainRoomStillStores(t *testing.T) {
	matrixServer, capture := newAvatarMatrixServer(t)
	team := avatarTestTeam("alpha")
	fake := &teamAvatarMatrix{}
	h, store := newTeamAvatarMatrixTestHandler(t, []*v1beta1.Team{team}, matrixServer.URL, fake)
	image := avatarTestPNG(t)
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}

	r := teamAvatarRequest(http.MethodPut, "alpha")
	r.Body = io.NopCloser(bytes.NewReader(image))
	rec := httptest.NewRecorder()
	h.PutTeam(rec, withAvatarCaller(r, admin))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT team avatar status = %d body=%s", rec.Code, rec.Body.String())
	}
	put := decodeAvatarPut(t, rec)
	if !put.OK || put.MatrixSynced || !strings.Contains(put.MatrixError, "main room") {
		t.Fatalf("response = %+v", put)
	}
	if capture.uploads != 0 || len(fake.states) != 0 {
		t.Fatalf("missing main room must not upload/write state: uploads=%d states=%d", capture.uploads, len(fake.states))
	}
	if stored, err := store.GetObject(context.Background(), teamAvatarKey("alpha")); err != nil || !bytes.Equal(stored, image) {
		t.Fatalf("stored team avatar lost: err=%v", err)
	}
}
