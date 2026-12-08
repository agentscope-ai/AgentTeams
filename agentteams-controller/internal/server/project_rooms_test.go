package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

// seedProjectRoomsStore seeds a dag project p1 (alpha-team) with an
// authoritative room in meta, a distinct source room, and three tasks:
// t1 has its own TaskMeta room, t2's TaskMeta room collides with the
// project room (dedupe priority check), t3 has no TaskMeta at all
// (best-effort skip check).
func seedProjectRoomsStore(t *testing.T) *ossfake.Memory {
	t.Helper()
	store := ossfake.NewMemory()
	putProject(store, "teams/alpha-team/shared/projects/p1/meta.json", map[string]any{
		"project_id": "p1", "title": "Alpha Project", "status": "active", "plan_type": "dag",
		"team_id":        "alpha-team",
		"room_id":        "!proj:matrix.local",
		"source_room_id": "!src:matrix.local",
		"tasks": []map[string]any{
			{"task_id": "t1", "title": "Task 1", "status": "completed"},
			{"task_id": "t2", "title": "Task 2", "status": "assigned"},
			{"task_id": "t3", "title": "Task 3", "status": "planned"},
		},
	})
	putProject(store, "teams/alpha-team/shared/tasks/t1/meta.json", map[string]any{
		"task_id": "t1", "project_id": "p1", "status": "completed", "room_id": "!task1:matrix.local",
	})
	// t2's room id equals the project room -> must collapse into the
	// "project" entry (first-wins), not appear twice.
	putProject(store, "teams/alpha-team/shared/tasks/t2/meta.json", map[string]any{
		"task_id": "t2", "project_id": "p1", "status": "assigned", "room_id": "!proj:matrix.local",
	})
	// t3: no TaskMeta on disk -> contributes nothing, never an error.
	return store
}

func TestGetProjectRooms_AuthoritativeList(t *testing.T) {
	store := seedProjectRoomsStore(t)
	h := newProjectTestHandler(t, store, team("alpha-team"))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/rooms", nil)
	req.SetPathValue("id", "p1")
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	rec := httptest.NewRecorder()
	h.GetProjectRooms(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp projectRoomsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.ProjectID != "p1" || resp.TeamID != "alpha-team" {
		t.Fatalf("identity wrong: %+v", resp)
	}
	if len(resp.Rooms) != 3 {
		t.Fatalf("rooms=%d, want 3 (project + source + t1; t2 deduped, t3 absent): %+v", len(resp.Rooms), resp.Rooms)
	}
	want := []projectRoomInfo{
		{RoomID: "!proj:matrix.local", Kind: "project", Title: "Alpha Project"},
		{RoomID: "!src:matrix.local", Kind: "source", Title: "Alpha Project"},
		{RoomID: "!task1:matrix.local", Kind: "task", TaskID: "t1", Title: "Task 1"},
	}
	for i, w := range want {
		if resp.Rooms[i] != w {
			t.Fatalf("rooms[%d]=%+v, want %+v", i, resp.Rooms[i], w)
		}
	}
}

func TestGetProjectRooms_LoopPlanUsesLoopTasks(t *testing.T) {
	store := ossfake.NewMemory()
	putProject(store, "teams/alpha-team/shared/projects/pl1/meta.json", map[string]any{
		"project_id": "pl1", "title": "Loop Project", "status": "active", "plan_type": "loop",
		"team_id": "alpha-team",
		"room_id": "!loopproj:matrix.local",
		"loop": map[string]any{
			"goal": "iterate", "stop_condition": "done", "current_iteration": 1,
			"max_iterations": 3, "status": "active",
			"tasks": []map[string]any{
				{"task_id": "l1", "title": "Loop Task", "status": "active"},
			},
		},
	})
	putProject(store, "teams/alpha-team/shared/tasks/l1/meta.json", map[string]any{
		"task_id": "l1", "project_id": "pl1", "status": "active", "room_id": "!looptask:matrix.local",
	})
	h := newProjectTestHandler(t, store, team("alpha-team"))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/pl1/rooms", nil)
	req.SetPathValue("id", "pl1")
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	rec := httptest.NewRecorder()
	h.GetProjectRooms(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp projectRoomsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Rooms) != 2 {
		t.Fatalf("rooms=%d, want 2: %+v", len(resp.Rooms), resp.Rooms)
	}
	if resp.Rooms[0].RoomID != "!loopproj:matrix.local" || resp.Rooms[0].Kind != "project" {
		t.Fatalf("first room wrong: %+v", resp.Rooms[0])
	}
	if resp.Rooms[1].RoomID != "!looptask:matrix.local" || resp.Rooms[1].Kind != "task" || resp.Rooms[1].TaskID != "l1" {
		t.Fatalf("task room wrong: %+v", resp.Rooms[1])
	}
}

func TestGetProjectRooms_TaskMetaOfOtherProjectIgnored(t *testing.T) {
	store := seedProjectRoomsStore(t)
	// A TaskMeta claiming t1's id but a different project: the handler must
	// reject it (id reuse across projects is possible in shared storage).
	putProject(store, "teams/alpha-team/shared/tasks/t1/meta.json", map[string]any{
		"task_id": "t1", "project_id": "p-other", "status": "completed", "room_id": "!injected:matrix.local",
	})
	h := newProjectTestHandler(t, store, team("alpha-team"))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/rooms", nil)
	req.SetPathValue("id", "p1")
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	rec := httptest.NewRecorder()
	h.GetProjectRooms(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, room := range mustRooms(t, rec) {
		if room.RoomID == "!injected:matrix.local" {
			t.Fatalf("foreign-project task room leaked: %+v", room)
		}
	}
}

func mustRooms(t *testing.T, rec *httptest.ResponseRecorder) []projectRoomInfo {
	t.Helper()
	var resp projectRoomsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp.Rooms
}

func TestGetProjectRooms_L2CrossTeam404(t *testing.T) {
	store := seedProjectRoomsStore(t)
	// L2 human controlling only beta-team: alpha-team's project must read
	// as non-existent (W4: never 403, ids cannot be enumerated).
	l2 := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "eve", Teams: []string{"beta-team"}}
	h := newProjectTestHandler(t, store, team("alpha-team"))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/rooms", nil)
	req.SetPathValue("id", "p1")
	req = withCaller(req, l2)
	rec := httptest.NewRecorder()
	h.GetProjectRooms(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want 404 (L2 cross-team existence hidden)", rec.Code)
	}
}

func TestGetProjectRooms_L2OwnTeamVisible(t *testing.T) {
	store := seedProjectRoomsStore(t)
	l2 := &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Username: "ada", Teams: []string{"alpha-team"}}
	h := newProjectTestHandler(t, store, team("alpha-team"))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/p1/rooms", nil)
	req.SetPathValue("id", "p1")
	req = withCaller(req, l2)
	rec := httptest.NewRecorder()
	h.GetProjectRooms(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s, want 200 (own team)", rec.Code, rec.Body.String())
	}
	if len(mustRooms(t, rec)) != 3 {
		t.Fatalf("rooms=%d, want 3", len(mustRooms(t, rec)))
	}
}

func TestGetProjectRooms_UnknownProject404(t *testing.T) {
	store := seedProjectRoomsStore(t)
	h := newProjectTestHandler(t, store, team("alpha-team"))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/nope/rooms", nil)
	req.SetPathValue("id", "nope")
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	rec := httptest.NewRecorder()
	h.GetProjectRooms(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want 404 for unknown project", rec.Code)
	}
}

func TestGetProjectRooms_EmptyID400(t *testing.T) {
	h := newProjectTestHandler(t, ossfake.NewMemory())

	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects//rooms", nil)
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	rec := httptest.NewRecorder()
	h.GetProjectRooms(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want 400 for empty id", rec.Code)
	}
}

// TestWorkflowResponse_ProjectRoomID pins the new authoritative field on the
// workflow view: present when meta carries room_id, omitted (omitempty) when
// it does not - consumers must read absence as "no authoritative room".
func TestWorkflowResponse_ProjectRoomID(t *testing.T) {
	store := ossfake.NewMemory()
	putProject(store, "teams/alpha-team/shared/projects/p1/meta.json", map[string]any{
		"project_id": "p1", "title": "With Room", "status": "active", "plan_type": "dag",
		"team_id": "alpha-team", "room_id": "!proj:matrix.local", "source_room_id": "!src:matrix.local",
	})
	putProject(store, "teams/alpha-team/shared/projects/p2/meta.json", map[string]any{
		"project_id": "p2", "title": "No Room Yet", "status": "planning", "plan_type": "dag",
		"team_id": "alpha-team", "source_room_id": "!src2:matrix.local",
	})
	h := newProjectTestHandler(t, store, team("alpha-team"))

	for _, tc := range []struct {
		id      string
		roomID  string
		omitted bool
	}{
		{id: "p1", roomID: "!proj:matrix.local"},
		{id: "p2", roomID: "", omitted: true},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+tc.id+"/workflow", nil)
		req.SetPathValue("id", tc.id)
		req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
		rec := httptest.NewRecorder()
		h.GetProjectWorkflow(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", tc.id, rec.Code, rec.Body.String())
		}
		var wf workflowResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &wf); err != nil {
			t.Fatalf("%s: decode: %v", tc.id, err)
		}
		if wf.ProjectRoomID != tc.roomID {
			t.Fatalf("%s: project_room_id=%q, want %q", tc.id, wf.ProjectRoomID, tc.roomID)
		}
		body := rec.Body.String()
		if tc.omitted && strings.Contains(body, "project_room_id") {
			t.Fatalf("%s: project_room_id must be omitted when absent, got %s", tc.id, body)
		}
		var raw struct {
			SourceRoomID  string `json:"source_room_id"`
			ProjectRoomID string `json:"project_room_id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("%s: raw decode: %v", tc.id, err)
		}
		wantSource := "!src:matrix.local"
		if tc.id == "p2" {
			wantSource = "!src2:matrix.local"
		}
		if raw.SourceRoomID != wantSource {
			t.Fatalf("%s: source_room_id=%q, want %q (regression)", tc.id, raw.SourceRoomID, wantSource)
		}
	}
}

// TestGetProjectRooms_LegacyProjectRoomIDOnly pins the yellow #30 legacy
// read-path compatibility on the controller legacy chain: a
// legacy-generation project whose meta.json names the project room
// project_room_id (no current room_id) surfaces that room with kind
// "project" - no re-backfilling required.
func TestGetProjectRooms_LegacyProjectRoomIDOnly(t *testing.T) {
	store := ossfake.NewMemory()
	putProject(store, "teams/alpha-team/shared/projects/leg1/meta.json", map[string]any{
		"project_id": "leg1", "title": "Legacy Project", "status": "active", "plan_type": "dag",
		"team_id":         "alpha-team",
		"project_room_id": "!legacyproj:matrix.local",
	})
	h := newProjectTestHandler(t, store, team("alpha-team"))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/leg1/rooms", nil)
	req.SetPathValue("id", "leg1")
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	rec := httptest.NewRecorder()
	h.GetProjectRooms(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp projectRoomsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Rooms) != 1 {
		t.Fatalf("rooms=%d, want 1 (legacy project room): %+v", len(resp.Rooms), resp.Rooms)
	}
	if resp.Rooms[0].RoomID != "!legacyproj:matrix.local" || resp.Rooms[0].Kind != "project" {
		t.Fatalf("room = %+v, want !legacyproj:matrix.local with kind project", resp.Rooms[0])
	}
}

// TestGetProjectRooms_LegacyProjectRoomIDDedupesWithRoomID pins first-wins
// dedup on the controller legacy chain: when meta.json carries both the
// current room_id and the legacy project_room_id with the same value,
// the room appears once (kind "project"), never twice.
func TestGetProjectRooms_LegacyProjectRoomIDDedupesWithRoomID(t *testing.T) {
	store := ossfake.NewMemory()
	putProject(store, "teams/alpha-team/shared/projects/leg2/meta.json", map[string]any{
		"project_id": "leg2", "title": "Both Fields", "status": "active", "plan_type": "dag",
		"team_id":         "alpha-team",
		"room_id":         "!both:matrix.local",
		"project_room_id": "!both:matrix.local",
	})
	h := newProjectTestHandler(t, store, team("alpha-team"))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/leg2/rooms", nil)
	req.SetPathValue("id", "leg2")
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	rec := httptest.NewRecorder()
	h.GetProjectRooms(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp projectRoomsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Rooms) != 1 {
		t.Fatalf("rooms=%d, want 1 (deduped): %+v", len(resp.Rooms), resp.Rooms)
	}
	if resp.Rooms[0].RoomID != "!both:matrix.local" || resp.Rooms[0].Kind != "project" {
		t.Fatalf("room = %+v, want !both:matrix.local with kind project", resp.Rooms[0])
	}
}

// TestWorkflowResponse_LegacyProjectRoomIDFallback pins the yellow #30
// compatibility on the workflow view: a legacy meta document that names
// the project room project_room_id (no current room_id) still populates
// the workflow project_room_id field, so consumers see the project
// collaboration room.
func TestWorkflowResponse_LegacyProjectRoomIDFallback(t *testing.T) {
	store := ossfake.NewMemory()
	putProject(store, "teams/alpha-team/shared/projects/leg3/meta.json", map[string]any{
		"project_id": "leg3", "title": "Legacy Workflow", "status": "active", "plan_type": "dag",
		"team_id":         "alpha-team",
		"project_room_id": "!legacywf:matrix.local",
	})
	h := newProjectTestHandler(t, store, team("alpha-team"))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/leg3/workflow", nil)
	req.SetPathValue("id", "leg3")
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
	rec := httptest.NewRecorder()
	h.GetProjectWorkflow(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var wf workflowResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &wf); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if wf.ProjectRoomID != "!legacywf:matrix.local" {
		t.Fatalf("project_room_id=%q, want !legacywf:matrix.local (legacy fallback)", wf.ProjectRoomID)
	}
}
