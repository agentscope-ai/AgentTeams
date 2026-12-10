package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestTaskRoomArchivePermissions(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1beta1.AddToScheme(scheme)
	team := &v1beta1.Team{ObjectMeta: metav1.ObjectMeta{Name: "team-cr", Namespace: "default"}, Spec: v1beta1.TeamSpec{TeamName: "storage-team", Admin: &v1beta1.TeamAdminSpec{Name: "alice"}, WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "leader", Role: "team_leader"}}}}
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(team).Build()
	cases := []struct {
		name, role, user string
		teams            []string
		archive, remove  bool
	}{
		{"L1", authpkg.RoleAdmin, "root", nil, true, true},
		{"Manager", authpkg.RoleManager, "manager", nil, true, true},
		{"Team admin", authpkg.RoleHuman, "alice", []string{"team-cr"}, true, true},
		{"Leader", authpkg.RoleTeamLeader, "leader", []string{"team-cr"}, true, false},
		{"member", authpkg.RoleHuman, "bob", []string{"team-cr"}, false, false},
		{"other Team admin", authpkg.RoleHuman, "alice", []string{"other-team"}, false, false},
		{"other Leader", authpkg.RoleTeamLeader, "other-leader", []string{"team-cr"}, false, false},
		{"Worker", authpkg.RoleWorker, "worker", []string{"team-cr"}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer service-admin" {
					t.Errorf("wrong upstream identity")
				}
				if r.Method == http.MethodPost {
					writes++
					w.Write([]byte(`{}`))
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"is_task_room": true, "archived": true, "room_meta": map[string]any{"roomKind": "task_room", "teamName": "storage-team", "teamAdmin": map[string]any{"userId": "@forged:test"}}})
			}))
			defer upstream.Close()
			h := NewTaskRoomArchiveHandler(ServerDeps{Client: k8s, OSS: ossfake.NewMemory(), Namespace: "default", MatrixConfig: matrix.Config{ServerURL: upstream.URL}})
			h.adminToken = func(context.Context) (string, error) { return "service-admin", nil }
			caller := &authpkg.CallerIdentity{Role: tc.role, Username: tc.user, WorkerName: tc.user, Teams: tc.teams, HumanPermissionLevel: 2}
			for _, action := range []string{"archive", "unarchive", "delete"} {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/task-rooms/!room:test/"+action, nil)
				req.SetPathValue("roomId", "!room:test")
				req = req.WithContext(context.WithValue(req.Context(), authpkg.CallerKeyForTest(), caller))
				rec := httptest.NewRecorder()
				h.Mutate(action)(rec, req)
				allowed := tc.archive
				if action == "delete" {
					allowed = tc.remove
				}
				want := http.StatusForbidden
				if allowed {
					want = http.StatusOK
				}
				if rec.Code != want {
					t.Fatalf("%s: got %d, want %d: %s", action, rec.Code, want, rec.Body.String())
				}
			}
			expected := 0
			if tc.archive {
				expected += 2
			}
			if tc.remove {
				expected++
			}
			if writes != expected {
				t.Fatalf("writes=%d want=%d", writes, expected)
			}
		})
	}
}

func TestTaskRoomArchiveEligibility(t *testing.T) {
	for _, kind := range []string{"dm", "group_room", "team_room", "task_room"} {
		t.Run(kind, func(t *testing.T) {
			writes := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					writes++
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"is_task_room": kind == "task_room", "archived": false, "room_meta": map[string]any{"roomKind": kind}})
			}))
			defer upstream.Close()
			h := NewTaskRoomArchiveHandler(ServerDeps{MatrixConfig: matrix.Config{ServerURL: upstream.URL}})
			h.adminToken = func(context.Context) (string, error) { return "admin", nil }
			req := httptest.NewRequest(http.MethodPost, "/", nil)
			req.SetPathValue("roomId", "!room:test")
			req = req.WithContext(context.WithValue(req.Context(), authpkg.CallerKeyForTest(), &authpkg.CallerIdentity{Role: authpkg.RoleAdmin}))
			rec := httptest.NewRecorder()
			h.Mutate("delete")(rec, req)
			if rec.Code != 403 || writes != 0 {
				t.Fatalf("kind=%s code=%d writes=%d", kind, rec.Code, writes)
			}
		})
	}
}

func TestTaskRoomArchiveListUsesOwnIdentityAndTeamScope(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1beta1.AddToScheme(scheme)
	team := &v1beta1.Team{ObjectMeta: metav1.ObjectMeta{Name: "team-cr", Namespace: "default"}, Spec: v1beta1.TeamSpec{TeamName: "storage-team", Admin: &v1beta1.TeamAdminSpec{Name: "alice"}}}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer own-matrix-token" {
			t.Errorf("list used a different account identity")
		}
		q := r.URL.Query()
		if q.Get("team_admin") != "@alice:test" || q.Get("human_member") != "@bob:test" || q.Get("role") != "" {
			t.Errorf("bad filters: %s", r.URL.RawQuery)
		}
		json.NewEncoder(w).Encode(map[string]any{"rooms": []map[string]any{
			{"room_id": "!own:test", "room_meta": map[string]any{"roomKind": "task_room", "teamName": "storage-team"}, "can_archive": true, "can_delete": true},
			{"room_id": "!other:test", "room_meta": map[string]any{"roomKind": "task_room", "teamName": "other-team"}},
			{"room_id": "!group:test", "room_meta": map[string]any{"roomKind": "group_room", "teamName": "storage-team"}},
		}})
	}))
	defer upstream.Close()
	h := NewTaskRoomArchiveHandler(ServerDeps{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(team).Build(), Namespace: "default", MatrixConfig: matrix.Config{ServerURL: upstream.URL}})
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "bob", MatrixUserID: "@bob:test", HumanPermissionLevel: 2, Teams: []string{"team-cr"}}
	req := httptest.NewRequest(http.MethodGet, "/?team_admin=%40alice%3Atest&human_member=%40bob%3Atest&role=admin", nil)
	req.Header.Set("Authorization", "bearer own-matrix-token")
	req = req.WithContext(context.WithValue(req.Context(), authpkg.CallerKeyForTest(), caller))
	rec := httptest.NewRecorder()
	h.List(rec, req)
	if rec.Code != 200 {
		t.Fatal(rec.Body.String())
	}
	var response struct {
		Rooms []map[string]any `json:"rooms"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &response)
	if len(response.Rooms) != 1 || response.Rooms[0]["room_id"] != "!own:test" || response.Rooms[0]["can_archive"] != false || response.Rooms[0]["can_delete"] != false {
		t.Fatalf("unexpected visibility/capabilities: %s", rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Error("account-scoped result must not be shared-cached")
	}
}

func TestTaskRoomArchiveRejectsAnonymousBeforeAccessingMatrix(t *testing.T) {
	h := NewTaskRoomArchiveHandler(ServerDeps{})
	h.adminToken = func(context.Context) (string, error) {
		t.Fatal("anonymous caller accessed admin credential")
		return "", nil
	}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.SetPathValue("roomId", "!task:test")
	for _, handler := range []http.HandlerFunc{h.List, h.Status, h.Mutate("archive"), h.Mutate("delete")} {
		rec := httptest.NewRecorder()
		handler(rec, req)
		if rec.Code != 401 {
			t.Fatalf("got %d want 401", rec.Code)
		}
	}
}

func TestTaskRoomArchiveLeaderUsesCanonicalCRIdentity(t *testing.T) {
	team := v1beta1.Team{ObjectMeta: metav1.ObjectMeta{Name: "team-cr"}, Spec: v1beta1.TeamSpec{TeamName: "storage-team", WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "leader-cr", Role: "team_leader"}}}}
	meta := map[string]any{"roomKind": "task_room", "teamName": "storage-team"}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "leader-cr", WorkerName: "leader-runtime", Team: team.Name}
	read, archive, remove := taskRoomRights(caller, meta, []v1beta1.Team{team})
	if !read || !archive || remove {
		t.Fatalf("Leader runtime alias lost its CR permissions: read=%v archive=%v delete=%v", read, archive, remove)
	}
	caller.Username, caller.WorkerName = "other-cr", "leader-cr"
	read, archive, remove = taskRoomRights(caller, meta, []v1beta1.Team{team})
	if read || archive || remove {
		t.Fatal("runtime name must not impersonate the owning Leader CR")
	}
}

func TestTaskRoomArchiveMatchesExistingTeamNameAliases(t *testing.T) {
	team := v1beta1.Team{ObjectMeta: metav1.ObjectMeta{Name: "team-cr"}, Spec: v1beta1.TeamSpec{TeamName: "storage-team", Admin: &v1beta1.TeamAdminSpec{Name: "alice"}, WorkerMembers: []v1beta1.TeamWorkerRef{{Name: "leader-cr", Role: "team_leader"}}}}
	for _, roomTeam := range []string{team.Name, team.Spec.TeamName} {
		for _, scope := range []string{team.Name, team.Spec.TeamName} {
			for _, role := range []string{authpkg.RoleHuman, authpkg.RoleTeamLeader} {
				caller := &authpkg.CallerIdentity{Role: role, Username: "alice", HumanPermissionLevel: 2, Teams: []string{scope}}
				if role == authpkg.RoleTeamLeader {
					caller.Username, caller.WorkerName = "leader-cr", "leader-runtime"
					caller.Team, caller.Teams = scope, nil
				}
				read, archive, remove := taskRoomRights(caller, map[string]any{"roomKind": "task_room", "teamName": roomTeam}, []v1beta1.Team{team})
				if !read || !archive || remove != (role == authpkg.RoleHuman) {
					t.Fatalf("role=%s roomTeam=%s scope=%s: read=%v archive=%v delete=%v", role, roomTeam, scope, read, archive, remove)
				}
			}
		}
	}
}

type taskRoomCleanupStorage struct {
	*ossfake.Memory
	failKey string
}

func (s *taskRoomCleanupStorage) DeleteObject(ctx context.Context, key string) error {
	if key == s.failKey {
		return errors.New("storage unavailable")
	}
	return s.Memory.DeleteObject(ctx, key)
}

func TestDeleteTaskRoomRemovesFilesAndReportsForItsTasks(t *testing.T) {
	store := &taskRoomCleanupStorage{Memory: ossfake.NewMemory()}
	const root = "teams/storage-team/shared/"
	objects := map[string]string{
		root + "tasks/main/meta.json":                          `{"task_id":"main","room_id":"!room:test","status":"completed"}`,
		root + "tasks/main/reports/run/report.md":              "report",
		root + "tasks/main/":                                   "",
		root + "tasks/main":                                    "",
		root + "tasks/exec-release/meta.json":                  `{"task_id":"exec-release","main_task_id":"main","status":"completed"}`,
		root + "tasks/exec-release/artifacts/build.zip":        "build",
		root + "tasks/exec-release-sibling/meta.json":          `{"task_id":"exec-release-sibling","room_id":"!different:test","status":"completed"}`,
		root + "tasks/exec-release-sibling/artifacts/keep.zip": "keep",
		root + "reports/unbound/report.md":                     "keep",
		root + "saved/copied.md":                               "keep",
		"teams/other/shared/tasks/main/meta.json":              `{"task_id":"main","room_id":"!room:test","status":"completed"}`,
	}
	for key, value := range objects {
		if err := store.PutObject(t.Context(), key, []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	matrixDeletes := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			matrixDeletes++
		}
		w.Write([]byte(`{"is_task_room":true,"archived":true,"room_meta":{"roomKind":"task_room","teamName":"storage-team","taskId":"main"}}`))
	}))
	defer upstream.Close()
	h := NewTaskRoomArchiveHandler(ServerDeps{OSS: store, MatrixConfig: matrix.Config{ServerURL: upstream.URL}})
	h.adminToken = func(context.Context) (string, error) { return "service-admin", nil }
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.SetPathValue("roomId", "!room:test")
	r = withCaller(r, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	metaKey := root + "tasks/main/meta.json"
	if err := store.PutObject(t.Context(), metaKey, []byte(`{"task_id":"main","room_id":"!room:test","status":"in_progress"}`)); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.Mutate("delete")(rec, r)
	if rec.Code != http.StatusConflict || matrixDeletes != 0 {
		t.Fatalf("active task deletion: status = %d, deletes = %d", rec.Code, matrixDeletes)
	}
	if _, err := store.GetObject(t.Context(), root+"tasks/main/reports/run/report.md"); err != nil {
		t.Fatalf("active task report should remain: %v", err)
	}
	if err := store.PutObject(t.Context(), metaKey, []byte(objects[metaKey])); err != nil {
		t.Fatal(err)
	}
	store.failKey = root + "tasks/main/reports/run/report.md"
	rec = httptest.NewRecorder()
	h.Mutate("delete")(rec, r)
	if rec.Code != http.StatusServiceUnavailable || matrixDeletes != 0 {
		t.Fatalf("failed sweep: status = %d, deletes = %d", rec.Code, matrixDeletes)
	}
	for _, key := range []string{metaKey, root + "tasks/exec-release/meta.json"} {
		if _, err := store.GetObject(t.Context(), key); err != nil {
			t.Fatalf("retry binding %s missing: %v", key, err)
		}
	}
	store.failKey = ""
	rec = httptest.NewRecorder()
	h.Mutate("delete")(rec, r)
	if rec.Code != http.StatusOK || matrixDeletes != 1 {
		t.Fatalf("status = %d, deletes = %d, body = %s", rec.Code, matrixDeletes, rec.Body.String())
	}
	for key, value := range objects {
		_, err := store.GetObject(t.Context(), key)
		if value == "keep" || strings.Contains(key, "/exec-release-sibling/") || key == "teams/other/shared/tasks/main/meta.json" {
			if err != nil {
				t.Errorf("unrelated file %s was removed: %v", key, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("task file %s remains: %v", key, err)
		}
	}
}
