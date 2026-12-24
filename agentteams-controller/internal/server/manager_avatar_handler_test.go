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

func avatarTestManager(name string) *v1beta1.Manager {
	return &v1beta1.Manager{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
	}
}

func newManagerAvatarTestHandler(t *testing.T, managers []*v1beta1.Manager) (*managerAvatarHandler, *ossfake.Memory) {
	t.Helper()
	builder := fake.NewClientBuilder().WithScheme(newServerTestScheme(t))
	for _, manager := range managers {
		builder = builder.WithObjects(manager)
	}
	store := ossfake.NewMemory()
	return newManagerAvatarHandler(builder.Build(), "default", store), store
}

func managerAvatarRequest(method, name string) *http.Request {
	r := httptest.NewRequest(method, "/api/v1/managers/"+name+"/avatar", nil)
	r.SetPathValue("name", name)
	return r
}

func TestManagerAvatarPutStoresAndServesImageAndETag(t *testing.T) {
	h, store := newManagerAvatarTestHandler(t, []*v1beta1.Manager{avatarTestManager("mgr")})
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	image := avatarTestPNG(t)

	r := managerAvatarRequest(http.MethodPut, "mgr")
	r.Body = io.NopCloser(bytes.NewReader(image))
	rec := httptest.NewRecorder()
	h.PutManager(rec, withAvatarCaller(r, admin))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT manager avatar status = %d body=%s", rec.Code, rec.Body.String())
	}
	if stored, err := store.GetObject(context.Background(), managerAvatarKey("mgr")); err != nil || !bytes.Equal(stored, image) {
		t.Fatalf("manager avatar not stored: err=%v", err)
	}

	get := httptest.NewRecorder()
	h.GetManager(get, withAvatarCaller(managerAvatarRequest(http.MethodGet, "mgr"), admin))
	if get.Code != http.StatusOK || get.Header().Get("ETag") == "" {
		t.Fatalf("GET manager avatar status = %d etag=%q", get.Code, get.Header().Get("ETag"))
	}
	if body, err := io.ReadAll(get.Result().Body); err != nil || !bytes.Equal(body, image) {
		t.Fatalf("GET manager avatar body mismatch: err=%v", err)
	}

	// If-None-Match with the current ETag returns 304.
	etag := get.Header().Get("ETag")
	cond := managerAvatarRequest(http.MethodGet, "mgr")
	cond.Header.Set("If-None-Match", etag)
	condRec := httptest.NewRecorder()
	h.GetManager(condRec, withAvatarCaller(cond, admin))
	if condRec.Code != http.StatusNotModified {
		t.Fatalf("conditional GET status = %d, want 304", condRec.Code)
	}
}

func TestManagerAvatarWriteRequiresAdmin(t *testing.T) {
	h, store := newManagerAvatarTestHandler(t, []*v1beta1.Manager{avatarTestManager("mgr")})
	image := avatarTestPNG(t)
	for _, caller := range []*authpkg.CallerIdentity{
		{Role: authpkg.RoleHuman, HumanPermissionLevel: 1, Username: "l1"},
		{Role: authpkg.RoleHuman, HumanPermissionLevel: 2, Teams: []string{"team-a"}},
		{Role: authpkg.RoleTeamLeader, Team: "team-a"},
		{Role: authpkg.RoleWorker, WorkerName: "worker-a"},
	} {
		r := managerAvatarRequest(http.MethodPut, "mgr")
		r.Body = io.NopCloser(bytes.NewReader(image))
		rec := httptest.NewRecorder()
		h.PutManager(rec, withAvatarCaller(r, caller))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("caller %s PUT status = %d, want 403", caller.Role, rec.Code)
		}
	}
	if _, err := store.GetObject(context.Background(), managerAvatarKey("mgr")); err == nil {
		t.Fatal("non-admin upload was stored")
	}

	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	missing := httptest.NewRecorder()
	h.GetManager(missing, withAvatarCaller(managerAvatarRequest(http.MethodGet, "ghost"), admin))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("GET unknown manager status = %d, want 404", missing.Code)
	}
	r := managerAvatarRequest(http.MethodPut, "mgr")
	r.Body = io.NopCloser(bytes.NewReader([]byte("not an image")))
	rec := httptest.NewRecorder()
	h.PutManager(rec, withAvatarCaller(r, admin))
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("PUT non-image status = %d, want 415", rec.Code)
	}
}

func TestManagerAvatarDeleteRemovesStoredImageAndIsIdempotent(t *testing.T) {
	h, store := newManagerAvatarTestHandler(t, []*v1beta1.Manager{avatarTestManager("mgr")})
	admin := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	if err := store.PutObject(context.Background(), managerAvatarKey("mgr"), avatarTestPNG(t)); err != nil {
		t.Fatalf("seed: %v", err)
	}

	del := httptest.NewRecorder()
	h.DeleteManager(del, withAvatarCaller(managerAvatarRequest(http.MethodDelete, "mgr"), admin))
	if del.Code != http.StatusNoContent {
		t.Fatalf("admin DELETE status = %d body=%s", del.Code, del.Body.String())
	}
	if _, err := store.GetObject(context.Background(), managerAvatarKey("mgr")); err == nil {
		t.Fatal("manager avatar still stored after DELETE")
	}
	delAgain := httptest.NewRecorder()
	h.DeleteManager(delAgain, withAvatarCaller(managerAvatarRequest(http.MethodDelete, "mgr"), admin))
	if delAgain.Code != http.StatusNoContent {
		t.Fatalf("idempotent DELETE status = %d", delAgain.Code)
	}
	get := httptest.NewRecorder()
	h.GetManager(get, withAvatarCaller(managerAvatarRequest(http.MethodGet, "mgr"), admin))
	if get.Code != http.StatusNotFound {
		t.Fatalf("GET after DELETE status = %d", get.Code)
	}

	nonAdmin := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, HumanPermissionLevel: 1, Username: "l1"}
	rec := httptest.NewRecorder()
	h.DeleteManager(rec, withAvatarCaller(managerAvatarRequest(http.MethodDelete, "mgr"), nonAdmin))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin DELETE status = %d, want 403", rec.Code)
	}
}
