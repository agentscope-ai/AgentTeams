package task

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

const projectEventsOwnerQuery = "SELECT COALESCE(owner_scope,''), COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(owner_team_id,'') FROM projects WHERE project_uid = ?"

const projectEventsFeedQuery = "SELECT id, seq, task_id, kind, COALESCE(from_status,''), to_status, COALESCE(actor_id,''), COALESCE(action,''), created_at FROM task_events WHERE project_uid = ? AND id > ? ORDER BY id ASC LIMIT ?"

var projectEventsFeedCols = []string{"id", "seq", "task_id", "kind", "from_status", "to_status", "actor_id", "action", "created_at"}

// expectProjectRow emulates the L1 read order: GetProjectByRef's uid
// pass resolves the row (the COALESCE expressions guarantee non-NULL
// columns, so origin_room_id is emulated as "").
func expectProjectRow(mock sqlmock.Sqlmock, uid string) {
	mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryUID)).
		WithArgs(uid).
		WillReturnRows(sqlmock.NewRows(projectRowCols).
			AddRow(uid, "key-"+uid, "team", "team-1", "name-"+uid, "active", "team", "", []byte{}, int64(1), metaNow, metaNow, []byte("{}"), ""))
}

// expectReadACL emulates Authorize's owner/members/teams loads for a
// system actor (always allowed), matching the ACL test harness order.
func expectReadACL(mock sqlmock.Sqlmock, uid string) {
	mock.ExpectQuery(regexp.QuoteMeta(projectEventsOwnerQuery)).
		WithArgs(uid).
		WillReturnRows(sqlmock.NewRows([]string{"owner_scope", "owner_type", "owner_id", "owner_team_id"}).AddRow("team", "team", "", "team-1"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT principal_uid, role FROM project_members WHERE project_uid = ?")).
		WithArgs(uid).
		WillReturnRows(sqlmock.NewRows([]string{"principal_uid", "role"}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT team_uid, access_mode FROM project_teams WHERE project_uid = ?")).
		WithArgs(uid).
		WillReturnRows(sqlmock.NewRows([]string{"team_uid", "access_mode"}))
}

func systemEventsRequest(uid string, query string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/"+uid+"/events"+query, nil)
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-x")
	return req
}

// TestGetProjectEvents_ServesFeedShape pins the feed contract: write-
// ordered rows mapped onto the controller-local response shape, 200
// for an ACL-passing caller, no next_cursor at the tail.
func TestGetProjectEvents_ServesFeedShape(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	const uid = "prj-ev"
	expectProjectRow(mock, uid)
	expectReadACL(mock, uid)
	mock.ExpectQuery(regexp.QuoteMeta(projectEventsFeedQuery)).
		WithArgs(uid, int64(0), 51).
		WillReturnRows(sqlmock.NewRows(projectEventsFeedCols).
			AddRow(int64(1), int64(1), "task-1", "task.created", "", "planned", "proof-runner", "create", metaNow).
			AddRow(int64(2), int64(2), "task-1", "task.transition", "planned", "running", "worker-1", "", metaNow))

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, systemEventsRequest(uid, ""))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var body struct {
		ProjectID  string           `json:"project_id"`
		Events     []map[string]any `json:"events"`
		NextCursor string           `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v; body=%s", err, w.Body.String())
	}
	if body.ProjectID != uid {
		t.Fatalf("project_id=%q, want %q", body.ProjectID, uid)
	}
	if len(body.Events) != 2 {
		t.Fatalf("events=%d, want 2; body=%s", len(body.Events), w.Body.String())
	}
	e0, e1 := body.Events[0], body.Events[1]
	if e0["task_id"] != "task-1" || e0["to"] != "planned" || e0["action"] != "create" || e0["actor"] != "proof-runner" || int(e0["seq"].(float64)) != 1 {
		t.Fatalf("event[0] = %v, want create->planned identity", e0)
	}
	// Empty action column falls back to the event kind.
	if e1["action"] != "task.transition" || e1["from"] != "planned" || e1["to"] != "running" {
		t.Fatalf("event[1] = %v, want planned->running with kind fallback", e1)
	}
	if body.NextCursor != "" {
		t.Fatalf("next_cursor=%q at the tail, want empty", body.NextCursor)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestGetProjectEvents_Pagination pins cursor resume: a limit+1 probe
// that overflows issues next_cursor over the last served row; the next
// request resumes strictly after it and reaches the tail.
func TestGetProjectEvents_Pagination(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	const uid = "prj-pg"
	expectProjectRow(mock, uid)
	expectReadACL(mock, uid)
	mock.ExpectQuery(regexp.QuoteMeta(projectEventsFeedQuery)).
		WithArgs(uid, int64(0), 2).
		WillReturnRows(sqlmock.NewRows(projectEventsFeedCols).
			AddRow(int64(1), int64(1), "task-1", "task.created", "", "planned", "proof-runner", "create", metaNow).
			AddRow(int64(2), int64(2), "task-1", "task.transition", "planned", "running", "worker-1", "", metaNow))

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, systemEventsRequest(uid, "?limit=1"))
	if w.Code != http.StatusOK {
		t.Fatalf("page 1 status=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var page1 struct {
		Events     []map[string]any `json:"events"`
		NextCursor string           `json:"next_cursor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page1); err != nil {
		t.Fatalf("unmarshal page 1: %v", err)
	}
	if len(page1.Events) != 1 || page1.NextCursor == "" {
		t.Fatalf("page 1 = %d events, next_cursor=%q; want 1 + cursor", len(page1.Events), page1.NextCursor)
	}

	// Second request resumes after row id 1.
	expectProjectRow(mock, uid)
	expectReadACL(mock, uid)
	mock.ExpectQuery(regexp.QuoteMeta(projectEventsFeedQuery)).
		WithArgs(uid, int64(1), 2).
		WillReturnRows(sqlmock.NewRows(projectEventsFeedCols).
			AddRow(int64(2), int64(2), "task-1", "task.transition", "planned", "running", "worker-1", "", metaNow))
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, systemEventsRequest(uid, "?limit=1&cursor="+page1.NextCursor))
	if w2.Code != http.StatusOK {
		t.Fatalf("page 2 status=%d, want 200; body=%s", w2.Code, w2.Body.String())
	}
	var page2 struct {
		Events     []map[string]any `json:"events"`
		NextCursor string           `json:"next_cursor"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &page2); err != nil {
		t.Fatalf("unmarshal page 2: %v", err)
	}
	if len(page2.Events) != 1 || page2.NextCursor != "" {
		t.Fatalf("page 2 = %d events, next_cursor=%q; want 1 + tail", len(page2.Events), page2.NextCursor)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestGetProjectEvents_ForeignCursorExpires pins the reset answer for a
// well-formed base64 cursor of a foreign format (no version marker):
// 200 + cursor_expired + empty events, no feed query issued. The
// literal is base64url("legacy-tuple"), which decodes to a string
// without the "v1" prefix.
func TestGetProjectEvents_ForeignCursorExpires(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	const uid = "prj-fc"
	expectProjectRow(mock, uid)
	expectReadACL(mock, uid)

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, systemEventsRequest(uid, "?cursor=bGVnYWM5LXR1cGxl"))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200; body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Events        []map[string]any `json:"events"`
		CursorExpired bool             `json:"cursor_expired"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v; body=%s", err, w.Body.String())
	}
	if !body.CursorExpired || len(body.Events) != 0 {
		t.Fatalf("cursor_expired=%v events=%d; want reset answer", body.CursorExpired, len(body.Events))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestGetProjectEvents_UnknownProject404 pins the miss semantics: uid
// pass then key pass, both empty, answer 404 without any ACL load.
func TestGetProjectEvents_UnknownProject404(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryUID)).
		WithArgs("zz-miss").
		WillReturnRows(sqlmock.NewRows(projectRowCols))
	mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryKey)).
		WithArgs("zz-miss").
		WillReturnRows(sqlmock.NewRows(projectRowCols))
	expectProjectAliasMiss(mock, "zz-miss")

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, systemEventsRequest("zz-miss", ""))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want 404; body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestGetProjectEvents_DeniedIs404 pins the hiding contract on the
// feed: an outsider human (no membership, no team grant) reading an
// existing project gets 404 not_found, indistinguishable from missing.
func TestGetProjectEvents_DeniedIs404(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	const uid = "prj-dn"
	expectProjectRow(mock, uid)
	expectReadACL(mock, uid) // owner team-1; the human caller has no membership

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/"+uid+"/events", nil)
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "h-out")
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want 404 (W4 hiding); body=%s", w.Code, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
