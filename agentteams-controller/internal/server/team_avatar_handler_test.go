package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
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
	return newTeamAvatarHandler(builder.Build(), "default", store), store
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
	if del.Code != http.StatusNoContent {
		t.Fatalf("admin DELETE status = %d body=%s", del.Code, del.Body.String())
	}
	if _, err := store.GetObject(context.Background(), teamAvatarKey("alpha")); err == nil {
		t.Fatal("team avatar still stored after DELETE")
	}
	delAgain := httptest.NewRecorder()
	h.DeleteTeam(delAgain, withAvatarCaller(teamAvatarRequest(http.MethodDelete, "alpha"), admin))
	if delAgain.Code != http.StatusNoContent {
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
