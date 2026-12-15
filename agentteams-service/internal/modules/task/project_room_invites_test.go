package task

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httpapi"
)

const (
	projectRoomInviteRoomsQuery = "SELECT room_id, project_uid FROM project_rooms WHERE role = 'project' AND is_primary = 1 AND invalidated_at IS NULL ORDER BY room_id, project_uid"
	projectRoomInviteRefsQuery  = "SELECT project_uid, principal_uid FROM project_members WHERE project_uid IN (?) ORDER BY project_uid, principal_uid"
)

func newProjectRoomInviteTestHandler(t *testing.T) (*http.ServeMux, sqlmock.Sqlmock, sqlmock.Sqlmock) {
	t.Helper()
	workDB, workMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = workDB.Close() })
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resDB.Close() })
	store := NewStore(workDB)
	store.Res = resDB
	mux := http.NewServeMux()
	mux.Handle("GET "+ProjectRoomInvitesPath, (&ProjectRoomInvitesHandler{Store: store}).ListHTTP())
	return mux, workMock, resMock
}

func projectRoomInviteHumansQuery(refCount int) string {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", refCount), ",")
	return "SELECT h.human_uid, h.username, h.human_json FROM humans h " +
		"LEFT JOIN human_deletions d ON d.human_uid = h.human_uid " +
		"WHERE d.human_uid IS NULL AND (h.human_uid IN (" + placeholders + ") OR h.username IN (" + placeholders + "))"
}

func TestGetProjectRoomInvitesIncludesOnlyActiveDirectHumans(t *testing.T) {
	mux, workMock, resMock := newProjectRoomInviteTestHandler(t)

	resMock.ExpectQuery(regexp.QuoteMeta(projectRoomInviteRoomsQuery)).
		WillReturnRows(sqlmock.NewRows([]string{"room_id", "project_uid"}).
			AddRow("!project-a:mtx", "proj-a"))

	refs := []string{
		"alice", "h-admin", "h-contributor", "h-deleted", "h-inactive",
		"h-nomatrix", "h-owner", "h-reader", "h-reviewer", "worker-1",
	}
	memberRows := sqlmock.NewRows([]string{"project_uid", "principal_uid"})
	for _, ref := range refs {
		memberRows.AddRow("proj-a", ref)
	}
	workMock.ExpectQuery(regexp.QuoteMeta(projectRoomInviteRefsQuery)).
		WithArgs("proj-a").
		WillReturnRows(memberRows)

	active := func(uid, username, matrixUserID string) string {
		t.Helper()
		doc, err := json.Marshal(map[string]any{
			"metadata": map[string]any{"name": username},
			"spec":     map[string]any{"displayName": username},
			"status":   map[string]any{"phase": "Active", "matrixUserID": matrixUserID},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(doc)
	}
	humanRows := sqlmock.NewRows([]string{"human_uid", "username", "human_json"}).
		AddRow("h-owner", "alice", active("h-owner", "alice", "@alice:mtx")).
		AddRow("h-admin", "admin", `{"metadata":{"name":"admin"},"spec":{"displayName":"admin"},"status":{"phase":"Active","matrixUserId":"@admin:mtx"}}`).
		AddRow("h-reviewer", "reviewer", active("h-reviewer", "reviewer", "@reviewer:mtx")).
		AddRow("h-contributor", "contributor", active("h-contributor", "contributor", "@contributor:mtx")).
		AddRow("h-reader", "reader", active("h-reader", "reader", "@reader:mtx")).
		AddRow("h-inactive", "inactive", `{"metadata":{"name":"inactive"},"status":{"phase":"Pending","matrixUserID":"@inactive:mtx"}}`).
		AddRow("h-nomatrix", "nomatrix", `{"metadata":{"name":"nomatrix"},"status":{"phase":"Active"}}`)
	humanArgs := make([]driver.Value, 0, 2*len(refs))
	for _, ref := range refs {
		humanArgs = append(humanArgs, ref)
	}
	for _, ref := range refs {
		humanArgs = append(humanArgs, ref)
	}
	resMock.ExpectQuery(regexp.QuoteMeta(projectRoomInviteHumansQuery(len(refs)))).
		WithArgs(humanArgs...).
		WillReturnRows(humanRows)

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/room-invites", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}

	var body struct {
		Invites []map[string]any `json:"invites"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v (%s)", err, w.Body.String())
	}
	want := []string{"@admin:mtx", "@alice:mtx", "@contributor:mtx", "@reader:mtx", "@reviewer:mtx"}
	if len(body.Invites) != len(want) {
		t.Fatalf("invites = %v, want %d", body.Invites, len(want))
	}
	for i, invite := range body.Invites {
		if len(invite) != 2 || invite["room_id"] != "!project-a:mtx" || invite["matrix_user_id"] != want[i] {
			t.Fatalf("invite[%d] = %v, want room !project-a:mtx and matrix %s", i, invite, want[i])
		}
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("work expectations: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res expectations: %v", err)
	}
}

func TestGetProjectRoomInvitesEndpointUsesInternalAuth(t *testing.T) {
	mux, _, resMock := newProjectRoomInviteTestHandler(t)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	token := "internal-secret"
	guarded := httpapi.InternalAuth(token, 5*time.Minute, func() time.Time { return now }, mux)

	cases := []struct {
		name      string
		auth      string
		timestamp string
		requestID string
		want      int
	}{
		{name: "missing bearer", timestamp: now.Format(time.RFC3339), requestID: "req-1", want: http.StatusUnauthorized},
		{name: "wrong bearer", auth: "Bearer wrong", timestamp: now.Format(time.RFC3339), requestID: "req-2", want: http.StatusUnauthorized},
		{name: "missing timestamp", auth: "Bearer " + token, requestID: "req-3", want: http.StatusUnauthorized},
		{name: "missing request id", auth: "Bearer " + token, timestamp: now.Format(time.RFC3339), want: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/room-invites", nil)
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			if tc.timestamp != "" {
				req.Header.Set("X-AT-Timestamp", tc.timestamp)
			}
			if tc.requestID != "" {
				req.Header.Set("X-AT-Request-Id", tc.requestID)
			}
			w := httptest.NewRecorder()
			guarded.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %s)", w.Code, tc.want, w.Body.String())
			}
		})
	}

	resMock.ExpectQuery(regexp.QuoteMeta(projectRoomInviteRoomsQuery)).
		WillReturnRows(sqlmock.NewRows([]string{"room_id", "project_uid"}))
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/room-invites", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-AT-Timestamp", now.Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", "req-ok")
	w := httptest.NewRecorder()
	guarded.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("valid auth status = %d body=%s", w.Code, w.Body.String())
	}
	if got := strings.TrimSpace(w.Body.String()); got != `{"invites":[]}` {
		t.Fatalf("empty body = %s", got)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res expectations: %v", err)
	}
}

func TestGetProjectRoomInvitesStoreError(t *testing.T) {
	mux, _, resMock := newProjectRoomInviteTestHandler(t)
	resMock.ExpectQuery(regexp.QuoteMeta(projectRoomInviteRoomsQuery)).
		WillReturnError(errors.New("res unavailable"))

	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/room-invites", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res expectations: %v", err)
	}
}
