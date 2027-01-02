package task

// SPEC-PROJECT-UID-CA v2 construction tests: the A-side room->project
// inference in createTask and the C-side res.project_rooms binding write
// API (PUT /projects/{uid}/rooms). Store level is sqlmock-based (the
// service unit-test convention, DB-free); handler level covers the
// status-code contract of the new endpoint and the inference semantics.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

const roomBindingQuery = "SELECT project_uid FROM project_rooms WHERE room_id = ?"

// createTaskTail mocks the Store.Create write tail when the task carries
// no project team (F2 lazy workstream generation is skipped) and no
// quota/allowlist policies are configured: event seq + insert, audit,
// commit.
func createTaskTail(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
}

// TestCreateTaskRoomInferenceFillsProject is A-case 1 (hit fill): the
// task carries no project but its origin room is bound, so the binding
// fills the project and the created task joins that project's scope.
func TestCreateTaskRoomInferenceFillsProject(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resDB.Close() })
	workDB, workMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workDB.Close() })
	s := NewStore(workDB)
	s.Res = resDB
	h := &Handler{Store: s}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	resMock.ExpectQuery(regexp.QuoteMeta(roomBindingQuery)).
		WithArgs("!room-a:matrix-local").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow("proj-1"))
	workMock.ExpectQuery(regexp.QuoteMeta("FROM projects WHERE project_uid = ?")).
		WithArgs("proj-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"project_uid", "project_key", "owner_scope", "owner_team_id", "name", "status",
			"created_by_type", "created_by_id", "pause_sources_json", "version", "created_at", "updated_at", "metadata_json",
		}).AddRow("proj-1", "key-1", "team", "", "name-1", "active", "team", "", []byte{}, int64(1), time.Now(), time.Now(), []byte("{}")))
	workMock.ExpectBegin()
	workMock.ExpectExec(regexp.QuoteMeta("INSERT INTO tasks")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	createTaskTail(t, workMock)

	req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", strings.NewReader(
		"{\"id\":\"task-a\",\"title\":\"t-a\",\"room_id\":\"!room-a:matrix-local\"}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 (body %s)", w.Code, w.Body.String())
	}
	var view map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view["project_uid"] != "proj-1" {
		t.Fatalf("created task project_uid = %v, want proj-1 (the room binding)", view["project_uid"])
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res pool unmet expectations: %v", err)
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("work pool unmet expectations: %v", err)
	}
}

// TestCreateTaskRoomUnboundStaysProjectLess pins A1: an origin room without
// a project binding creates a project-less task (scope from claims); the
// project is an optional index, never a requirement, and no standalone
// project is materialised on the default path.
func TestCreateTaskRoomUnboundStaysProjectLess(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resDB.Close() })
	workDB, workMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workDB.Close() })
	s := NewStore(workDB)
	s.Res = resDB
	h := &Handler{Store: s}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	resMock.ExpectQuery(regexp.QuoteMeta(roomBindingQuery)).
		WithArgs("!room-b:matrix-local").
		WillReturnError(sql.ErrNoRows)
	workMock.ExpectBegin()
	workMock.ExpectExec(regexp.QuoteMeta("INSERT INTO tasks")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	createTaskTail(t, workMock)

	req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", strings.NewReader(
		"{\"id\":\"task-b\",\"title\":\"t-b\",\"room_id\":\"!room-b:matrix-local\"}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 (body %s)", w.Code, w.Body.String())
	}
	var view map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view["project_uid"] != "" && view["project_uid"] != nil {
		t.Fatalf("project_uid = %v, want empty (project-less)", view["project_uid"])
	}
	if view["scope_type"] != "principal" || view["scope_id"] != "svc-x" {
		t.Fatalf("scope = (%v,%v), want (principal,svc-x)", view["scope_type"], view["scope_id"])
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res pool unmet expectations: %v", err)
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("work pool unmet expectations: %v", err)
	}
}

// TestCreateTaskExplicitProjectWinsOverRoom is A-case 3: an explicit
// project_uid wins over the room binding - the res pool is never
// queried.
func TestCreateTaskExplicitProjectWinsOverRoom(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resDB.Close() })
	workDB, workMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workDB.Close() })
	s := NewStore(workDB)
	s.Res = resDB
	h := &Handler{Store: s}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	workMock.ExpectQuery(regexp.QuoteMeta("FROM projects WHERE project_uid = ?")).
		WithArgs("proj-explicit").
		WillReturnRows(sqlmock.NewRows([]string{
			"project_uid", "project_key", "owner_scope", "owner_team_id", "name", "status",
			"created_by_type", "created_by_id", "pause_sources_json", "version", "created_at", "updated_at", "metadata_json",
		}).AddRow("proj-explicit", "key-e", "team", "", "name-e", "active", "team", "", []byte{}, int64(1), time.Now(), time.Now(), []byte("{}")))
	workMock.ExpectBegin()
	workMock.ExpectExec(regexp.QuoteMeta("INSERT INTO tasks")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	createTaskTail(t, workMock)

	req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", strings.NewReader(
		"{\"id\":\"task-c\",\"title\":\"t-c\",\"room_id\":\"!room-c:matrix-local\",\"project_uid\":\"proj-explicit\"}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 (body %s)", w.Code, w.Body.String())
	}
	var view map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view["project_uid"] != "proj-explicit" {
		t.Fatalf("created task project_uid = %v, want the explicit proj-explicit", view["project_uid"])
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res pool must see NO query on the explicit path: %v", err)
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("work pool unmet expectations: %v", err)
	}
}

// TestCreateTaskNoRoomProjectLess pins A1 for a create with no origin room
// and no project: a team caller creates a team-scoped project-less task
// without standalone=true and without materialising a project.
func TestCreateTaskNoRoomProjectLess(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resDB.Close() })
	workDB, workMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workDB.Close() })
	s := NewStore(workDB)
	s.Res = resDB
	h := &Handler{Store: s}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	workMock.ExpectBegin()
	workMock.ExpectExec(regexp.QuoteMeta("INSERT INTO tasks")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	createTaskTail(t, workMock)

	req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", strings.NewReader(
		"{\"id\":\"task-d\",\"title\":\"t-d\"}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "leader")
	req.Header.Set("X-Atf-Actor", "l1")
	req.Header.Set("X-Atf-Team", "team-1")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 (body %s)", w.Code, w.Body.String())
	}
	var view map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view["project_uid"] != "" && view["project_uid"] != nil {
		t.Fatalf("project_uid = %v, want empty (project-less)", view["project_uid"])
	}
	if view["scope_type"] != "team" || view["scope_id"] != "team-1" || view["team_id"] != "team-1" {
		t.Fatalf("scope/team = (%v,%v,%v), want (team,team-1,team-1)", view["scope_type"], view["scope_id"], view["team_id"])
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res pool must see NO query without a room: %v", err)
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("work pool unmet expectations: %v", err)
	}
}

// TestCreateTaskRoomLookupErrorFailsCreate pins the fail-loud contract:
// a res pool lookup error fails the create (500) instead of silently
// writing an unlinked task = the defect the inference closes.
func TestCreateTaskRoomLookupErrorFailsCreate(t *testing.T) {
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resDB.Close() })
	workDB, workMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workDB.Close() })
	s := NewStore(workDB)
	s.Res = resDB
	h := &Handler{Store: s}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	resMock.ExpectQuery(regexp.QuoteMeta(roomBindingQuery)).
		WillReturnError(errors.New("res pool down"))

	req := httptest.NewRequest(http.MethodPost, "/internal/v1/tasks", strings.NewReader(
		"{\"id\":\"task-e\",\"title\":\"t-e\",\"room_id\":\"!room-e:matrix-local\"}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500 (body %s)", w.Code, w.Body.String())
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res pool unmet expectations: %v", err)
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("work pool must see NOTHING before the lookup fails: %v", err)
	}
}

// TestGetProjectUIDByRoomNoResPool pins the nil-res-pool contract
// (single-schema deployments): the lookup is a no-op that resolves to
// the empty project without an error.
func TestGetProjectUIDByRoomNoResPool(t *testing.T) {
	s := NewStore(nil)
	uid, err := s.GetProjectUIDByRoom(context.Background(), "!room-x")
	if err != nil || uid != "" {
		t.Fatalf("GetProjectUIDByRoom = (%q, %v), want empty uid and nil error on a nil res pool", uid, err)
	}
}

// ---------------------------------------------------------------------------
// C-side: PUT /projects/{uid}/rooms
// ---------------------------------------------------------------------------

// putProjectRoomSetup wires a handler with a work pool and a res pool.
// No expectation is pre-set: callers add expectProjectRow for every test
// that reaches the project lookup, and the binding-write expectation on
// the res pool. An unexpected work-pool query fails the test with a
// non-4xx status = the "validation paths touch nothing" guarantee.
func putProjectRoomSetup(t *testing.T) (*http.ServeMux, sqlmock.Sqlmock, sqlmock.Sqlmock) {
	t.Helper()
	workDB, workMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workDB.Close() })
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resDB.Close() })
	s := NewStore(workDB)
	s.Res = resDB
	h := &Handler{Store: s}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	return mux, workMock, resMock
}

// TestPutProjectRoomBinds is C-case 1: a fresh binding is accepted with
// the defaults applied (role=project, is_primary=false) and echoed back.
func TestPutProjectRoomBinds(t *testing.T) {
	mux, workMock, resMock := putProjectRoomSetup(t)
	expectProjectRow(workMock, "proj-1")
	resMock.ExpectBegin()
	resMock.ExpectExec(regexp.QuoteMeta("INSERT INTO project_rooms")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	resMock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
	resMock.ExpectCommit()

	req := httptest.NewRequest(http.MethodPut, "/internal/v1/projects/proj-1/rooms", strings.NewReader(
		"{\"room_id\":\"!room-1:matrix-local\"}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201 (body %s)", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["project_uid"] != "proj-1" || out["room_id"] != "!room-1:matrix-local" || out["role"] != "project" {
		t.Fatalf("response = %v, want project_uid=proj-1 room_id=!room-1 role=project", out)
	}
	if v, _ := out["is_primary"].(bool); v {
		t.Fatalf("is_primary = %v, want false (default)", out["is_primary"])
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("work pool unmet expectations: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res pool unmet expectations: %v", err)
	}
}

// TestPutProjectRoomAlreadyBound409 is C-case 2: the room_id primary key
// is strict - a room already bound to any project answers 409 (never
// last-wins).
func TestPutProjectRoomAlreadyBound409(t *testing.T) {
	mux, workMock, resMock := putProjectRoomSetup(t)
	expectProjectRow(workMock, "proj-1")
	resMock.ExpectBegin()
	resMock.ExpectExec(regexp.QuoteMeta("INSERT INTO project_rooms")).
		WillReturnError(errors.New("Error 1062 (23000): Duplicate entry '!room-1:matrix-local' for key 'project_rooms.PRIMARY'"))
	resMock.ExpectRollback()

	req := httptest.NewRequest(http.MethodPut, "/internal/v1/projects/proj-1/rooms", strings.NewReader(
		"{\"room_id\":\"!room-1:matrix-local\"}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("code = %d, want 409 (body %s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "conflict") {
		t.Fatalf("body missing conflict code: %s", w.Body.String())
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("work pool unmet expectations: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res pool unmet expectations: %v", err)
	}
}

// TestPutProjectRoomSecondPrimary409 is C-case 3: the
// uk_project_primary constraint denies a project's second primary room
// with the same 409 shape.
func TestPutProjectRoomSecondPrimary409(t *testing.T) {
	mux, workMock, resMock := putProjectRoomSetup(t)
	expectProjectRow(workMock, "proj-1")
	resMock.ExpectBegin()
	resMock.ExpectExec(regexp.QuoteMeta("INSERT INTO project_rooms")).
		WillReturnError(errors.New("Error 1062 (23000): Duplicate entry 'proj-1' for key 'project_rooms.uk_project_primary'"))
	resMock.ExpectRollback()

	req := httptest.NewRequest(http.MethodPut, "/internal/v1/projects/proj-1/rooms", strings.NewReader(
		"{\"room_id\":\"!room-2:matrix-local\",\"is_primary\":true}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("code = %d, want 409 (body %s)", w.Code, w.Body.String())
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("work pool unmet expectations: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res pool unmet expectations: %v", err)
	}
}

// TestPutProjectRoomMissingRoomID pins the 400 shape for the missing
// required field (no project lookup, no binding write).
func TestPutProjectRoomMissingRoomID(t *testing.T) {
	mux, _, _ := putProjectRoomSetup(t)
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/projects/proj-1/rooms", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400 (body %s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "invalid_request") {
		t.Fatalf("body missing invalid_request: %s", w.Body.String())
	}
}

// TestPutProjectRoomBadRole pins the role enum guard (400, never a
// DDL-level ENUM violation).
func TestPutProjectRoomBadRole(t *testing.T) {
	mux, _, _ := putProjectRoomSetup(t)
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/projects/proj-1/rooms", strings.NewReader(
		"{\"room_id\":\"!room-3:matrix-local\",\"role\":\"bogus\"}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400 (body %s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "invalid_request") {
		t.Fatalf("body missing invalid_request: %s", w.Body.String())
	}
}

// TestGetProjectRoomsLegacyProjectRoomIDOnly pins the legacy-generation
// A project whose committed metadata carries only project_room_id (the
// legacy name for the project's own room) reports it as provenance, not as
// an authoritative project room: legacy values must be backfilled into
// project_rooms before the UI treats them as bindings.
func TestGetProjectRoomsLegacyProjectRoomIDOnly(t *testing.T) {
	workDB, workMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workDB.Close() })
	s := NewStore(workDB) // no res pool: ListResProjectRooms is a nil no-op
	h := &Handler{Store: s}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	workMock.ExpectQuery(regexp.QuoteMeta("FROM projects WHERE project_uid = ?")).
		WithArgs("proj-legacy").
		WillReturnRows(sqlmock.NewRows([]string{
			"project_uid", "project_key", "owner_scope", "owner_team_id", "name", "status",
			"created_by_type", "created_by_id", "pause_sources_json", "version", "created_at", "updated_at",
			"metadata_json", "origin_room_id",
		}).AddRow("proj-legacy", "legacy-key", "team", "team-1", "legacy-proj", "active",
			"team", "", []byte{}, int64(1), time.Now(), time.Now(),
			[]byte(`{"project_room_id":"!legacy-room:matrix-local"}`), ""))
	workMock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE project_uid = ?")).
		WithArgs("proj-legacy").
		WillReturnRows(sqlmock.NewRows([]string{"id", "title", "origin_room_id"}))

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/proj-legacy/rooms", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	rooms, _ := resp["rooms"].([]any)
	if len(rooms) != 0 {
		t.Fatalf("rooms = %d entries (%v), want 0 before backfill", len(rooms), rooms)
	}
	prov, _ := resp["provenance"].([]any)
	if len(prov) != 1 {
		t.Fatalf("provenance = %d entries (%v), want exactly 1", len(prov), prov)
	}
	room, _ := prov[0].(map[string]any)
	if room["room_id"] != "!legacy-room:matrix-local" || room["kind"] != "legacy_project_room" {
		t.Fatalf("room = %v, want !legacy-room:matrix-local with kind legacy_project_room", room)
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// When the legacy meta's project_room_id equals the project's
// origin_room_id, provenance dedups first-wins: one entry, kind
// legacy_project_room (metadata is read before the origin column).
func TestGetProjectRoomsProjectRoomIDWinsOverOriginColumn(t *testing.T) {
	workDB, workMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workDB.Close() })
	s := NewStore(workDB)
	h := &Handler{Store: s}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	workMock.ExpectQuery(regexp.QuoteMeta("FROM projects WHERE project_uid = ?")).
		WithArgs("proj-dup").
		WillReturnRows(sqlmock.NewRows([]string{
			"project_uid", "project_key", "owner_scope", "owner_team_id", "name", "status",
			"created_by_type", "created_by_id", "pause_sources_json", "version", "created_at", "updated_at",
			"metadata_json", "origin_room_id",
		}).AddRow("proj-dup", "dup-key", "team", "team-1", "dup-proj", "active",
			"team", "", []byte{}, int64(1), time.Now(), time.Now(),
			[]byte(`{"project_room_id":"!dup-room:matrix-local"}`), "!dup-room:matrix-local"))
	workMock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE project_uid = ?")).
		WithArgs("proj-dup").
		WillReturnRows(sqlmock.NewRows([]string{"id", "title", "origin_room_id"}))

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/proj-dup/rooms", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	rooms, _ := resp["rooms"].([]any)
	if len(rooms) != 0 {
		t.Fatalf("rooms = %d entries (%v), want 0 before backfill", len(rooms), rooms)
	}
	prov, _ := resp["provenance"].([]any)
	if len(prov) != 1 {
		t.Fatalf("provenance = %d entries (%v), want exactly 1 (dedup)", len(prov), prov)
	}
	room, _ := prov[0].(map[string]any)
	if room["room_id"] != "!dup-room:matrix-local" || room["kind"] != "legacy_project_room" {
		t.Fatalf("room = %v, want kind legacy_project_room (first-wins over origin column)", room)
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
