package task

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCreateProjectRequiresProjectRoom pins the mandatory project-room rule
// at the HTTP boundary: a non-standalone create without a project room is
// rejected before any storage write.
func TestCreateProjectRequiresProjectRoom(t *testing.T) {
	h := &Handler{Store: NewStore(nil)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/projects", strings.NewReader(
		`{"project_key":"p1","name":"P1","owner_scope":"team","owner_team_id":"team-1"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400 (body %s)", w.Code, w.Body.String())
	}
}

// TestCreateProjectRejectsRuntimeRoomKind pins the DM/team/worker-room
// prohibition on the create path.
func TestCreateProjectRejectsRuntimeRoomKind(t *testing.T) {
	h := &Handler{Store: NewStore(nil)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	for _, kind := range []string{"direct_room", "team_room", "worker_room", "task_room"} {
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/projects", strings.NewReader(
			`{"project_key":"p1","name":"P1","owner_scope":"team","owner_team_id":"team-1","project_room_id":"!r:matrix","project_room_kind":"`+kind+`"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("kind %s: code = %d, want 400 (body %s)", kind, w.Code, w.Body.String())
		}
	}
}

// TestPutProjectRoomRejectsRuntimeRoomKind pins the same prohibition on the
// binding write path (the bindings already in the DB may be old; new writes
// may not create more).
func TestPutProjectRoomRejectsRuntimeRoomKind(t *testing.T) {
	h := &Handler{Store: NewStore(nil)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/projects/p1/rooms", strings.NewReader(
		`{"room_id":"!r:matrix","role":"project","is_primary":true,"room_kind":"direct_room"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("code = %d, want 409 (body %s)", w.Code, w.Body.String())
	}
}
