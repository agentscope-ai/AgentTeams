package task

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func membersOf(ms ...ACLMember) []ACLMember { return ms }

func TestGuardProjectACLReplacementAdmin(t *testing.T) {
	before := &ProjectACLDetail{Members: membersOf(
		ACLMember{PrincipalUID: "owner", Role: "owner"},
		ACLMember{PrincipalUID: "admin", Role: "admin"},
		ACLMember{PrincipalUID: "peer", Role: "admin"},
		ACLMember{PrincipalUID: "rev", Role: "reviewer"},
	)}
	cases := []struct {
		name string
		upd  []ACLMember
		want error
	}{
		{
			name: "adds a new admin",
			upd:  membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "peer", Role: "admin"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}, ACLMember{PrincipalUID: "new", Role: "admin"}),
		},
		{
			name: "promotes a reviewer to admin",
			upd:  membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "peer", Role: "admin"}, ACLMember{PrincipalUID: "rev", Role: "admin"}),
		},
		{
			name: "removes a reviewer",
			upd:  membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "peer", Role: "admin"}),
		},
		{
			name: "no-op",
			upd:  membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "peer", Role: "admin"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
		},
		{
			name: "removes peer admin",
			upd:  membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
			want: ErrACLCannotManagePeerAdmin,
		},
		{
			name: "demotes peer admin",
			upd:  membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "peer", Role: "reader"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
			want: ErrACLCannotManagePeerAdmin,
		},
		{
			name: "removes owner",
			upd:  membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "peer", Role: "admin"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
			want: ErrACLCannotManagePeerAdmin,
		},
		{
			name: "demotes owner",
			upd:  membersOf(ACLMember{PrincipalUID: "owner", Role: "reader"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "peer", Role: "admin"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
			want: ErrACLCannotManagePeerAdmin,
		},
		{
			name: "promotes self to owner",
			upd:  membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "owner"}, ACLMember{PrincipalUID: "peer", Role: "admin"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
			want: ErrACLCannotManagePeerAdmin,
		},
		{
			name: "adds another owner",
			upd:  membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "peer", Role: "admin"}, ACLMember{PrincipalUID: "rev", Role: "owner"}),
			want: ErrACLCannotManagePeerAdmin,
		},
		{
			name: "demotes self",
			upd:  membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "reviewer"}, ACLMember{PrincipalUID: "peer", Role: "admin"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
			want: ErrACLCannotManagePeerAdmin,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := guardProjectACLReplacement(before, ACLUpdate{Members: tc.upd}, "admin")
			if tc.want == nil {
				if err != nil {
					t.Fatalf("guard = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("guard = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestGuardProjectACLReplacementOwnerlessPromotion(t *testing.T) {
	before := &ProjectACLDetail{Members: membersOf(
		ACLMember{PrincipalUID: "admin", Role: "admin"},
		ACLMember{PrincipalUID: "rev", Role: "reviewer"},
	)}
	for _, upd := range [][]ACLMember{
		membersOf(ACLMember{PrincipalUID: "admin", Role: "owner"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
		membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "rev", Role: "owner"}),
	} {
		err := guardProjectACLReplacement(before, ACLUpdate{Members: upd}, "admin")
		if !errors.Is(err, ErrACLCannotManagePeerAdmin) {
			t.Fatalf("admin owner promotion err = %v, want ErrACLCannotManagePeerAdmin", err)
		}
	}
}

func TestGuardProjectACLReplacementOwnerInvariant(t *testing.T) {
	withOwner := &ProjectACLDetail{Members: membersOf(
		ACLMember{PrincipalUID: "owner", Role: "owner"},
		ACLMember{PrincipalUID: "admin", Role: "admin"},
	)}
	ownerless := &ProjectACLDetail{Members: membersOf(
		ACLMember{PrincipalUID: "admin", Role: "admin"},
	)}
	cases := []struct {
		name      string
		before    *ProjectACLDetail
		upd       []ACLMember
		caller    string
		wantError error
	}{
		{
			name:      "owner removal rejected",
			before:    withOwner,
			upd:       membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}),
			caller:    "owner",
			wantError: ErrACLLastOwner,
		},
		{
			name:      "owner demotion rejected",
			before:    withOwner,
			upd:       membersOf(ACLMember{PrincipalUID: "owner", Role: "reader"}, ACLMember{PrincipalUID: "admin", Role: "admin"}),
			caller:    "owner",
			wantError: ErrACLLastOwner,
		},
		{
			name:      "system cannot remove last owner",
			before:    withOwner,
			upd:       membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}),
			caller:    "system",
			wantError: ErrACLLastOwner,
		},
		{
			name:   "owner preserved",
			before: withOwner,
			upd:    membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}),
			caller: "owner",
		},
		{
			name:   "owner transferred to replacement",
			before: withOwner,
			upd:    membersOf(ACLMember{PrincipalUID: "owner2", Role: "owner"}, ACLMember{PrincipalUID: "owner", Role: "admin"}),
			caller: "owner",
		},
		{
			name:   "ownerless may stay ownerless",
			before: ownerless,
			upd:    membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}),
			caller: "system",
		},
		{
			name:   "ownerless may gain an owner",
			before: ownerless,
			upd:    membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "owner", Role: "owner"}),
			caller: "system",
		},
		{
			name:   "owner may demote an admin",
			before: withOwner,
			upd:    membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "reader"}),
			caller: "owner",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := guardProjectACLReplacement(tc.before, ACLUpdate{Members: tc.upd}, tc.caller)
			if tc.wantError == nil {
				if err != nil {
					t.Fatalf("guard = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tc.wantError) {
				t.Fatalf("guard = %v, want %v", err, tc.wantError)
			}
		})
	}
}

type aclHTTPState struct {
	uid        string
	ownerScope string
	ownerType  string
	ownerID    string
	ownerTeam  string
	version    int64
	members    []ACLMember
	teams      []ACLTeam
}

func newACLHTTPHandler(t *testing.T) (*http.ServeMux, sqlmock.Sqlmock, func()) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	s := NewStore(db)
	h := &Handler{Store: s, ACL: NewACLEvaluator(s)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	return mux, mock, func() { _ = db.Close() }
}

func expectACLLoadForManager(mock sqlmock.Sqlmock, st aclHTTPState) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(owner_scope,''), COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(owner_team_id,'') FROM projects WHERE project_uid = ?")).
		WithArgs(st.uid).
		WillReturnRows(sqlmock.NewRows([]string{"owner_scope", "owner_type", "owner_id", "owner_team_id"}).
			AddRow(st.ownerScope, st.ownerType, st.ownerID, st.ownerTeam))
	expectACLLoadLists(mock, st, "SELECT principal_uid, role FROM project_members WHERE project_uid = ?", "SELECT team_uid, access_mode FROM project_teams WHERE project_uid = ?")
}

func expectACLLoadLists(mock sqlmock.Sqlmock, st aclHTTPState, memberQuery, teamQuery string) {
	mrows := sqlmock.NewRows([]string{"principal_uid", "role"})
	for _, m := range st.members {
		mrows.AddRow(m.PrincipalUID, m.Role)
	}
	mock.ExpectQuery(regexp.QuoteMeta(memberQuery)).WithArgs(st.uid).WillReturnRows(mrows)
	trows := sqlmock.NewRows([]string{"team_uid", "access_mode"})
	for _, tm := range st.teams {
		trows.AddRow(tm.TeamUID, tm.AccessMode)
	}
	mock.ExpectQuery(regexp.QuoteMeta(teamQuery)).WithArgs(st.uid).WillReturnRows(trows)
}

func expectACLReplaceLock(mock sqlmock.Sqlmock, st aclHTTPState) {
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(owner_team_id,''), acl_version FROM projects WHERE project_uid = ? FOR UPDATE")).
		WithArgs(st.uid).
		WillReturnRows(sqlmock.NewRows([]string{"owner_type", "owner_id", "owner_team_id", "acl_version"}).
			AddRow(st.ownerType, st.ownerID, st.ownerTeam, st.version))
	expectACLLoadLists(mock, st, "SELECT principal_uid, role FROM project_members WHERE project_uid = ?", "SELECT team_uid, access_mode, COALESCE(workspace_scope,'') FROM project_teams WHERE project_uid = ?")
}

func expectACLDetailRead(mock sqlmock.Sqlmock, st aclHTTPState) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(owner_team_id,''), acl_version FROM projects WHERE project_uid = ?")).
		WithArgs(st.uid).
		WillReturnRows(sqlmock.NewRows([]string{"owner_type", "owner_id", "owner_team_id", "acl_version"}).
			AddRow(st.ownerType, st.ownerID, st.ownerTeam, st.version))
	expectACLLoadLists(mock, st, "SELECT principal_uid, role FROM project_members WHERE project_uid = ? ORDER BY principal_uid", "SELECT team_uid, access_mode, COALESCE(workspace_scope,'') FROM project_teams WHERE project_uid = ? ORDER BY team_uid")
}

func expectACLReplaceSuccess(mock sqlmock.Sqlmock, before, after aclHTTPState, actorType, actorID string) {
	expectACLReplaceLock(mock, before)
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM project_members WHERE project_uid = ?")).
		WithArgs(before.uid).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM project_teams WHERE project_uid = ?")).
		WithArgs(before.uid).WillReturnResult(sqlmock.NewResult(0, 1))
	for _, m := range after.members {
		mock.ExpectExec(regexp.QuoteMeta("INSERT INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, ?, 1, ?, ?)")).
			WithArgs(before.uid, m.PrincipalUID, m.Role, sqlmock.AnyArg(), sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(0, 1))
	}
	for _, tm := range after.teams {
		mock.ExpectExec(regexp.QuoteMeta("INSERT INTO project_teams (project_uid, team_uid, workspace_scope, access_mode, version, created_at, updated_at) VALUES (?, ?, ?, ?, 1, ?, ?)")).
			WithArgs(before.uid, tm.TeamUID, sqlmock.AnyArg(), tm.AccessMode, sqlmock.AnyArg(), sqlmock.AnyArg()).
			WillReturnResult(sqlmock.NewResult(0, 1))
	}
	if owner := aclOwnerUID(after.members); owner != "" {
		mock.ExpectExec(regexp.QuoteMeta("UPDATE projects SET owner_type = 'human', owner_id = ?, updated_at = ? WHERE project_uid = ?")).
			WithArgs(owner, sqlmock.AnyArg(), before.uid).WillReturnResult(sqlmock.NewResult(0, 1))
	}
	mock.ExpectExec(regexp.QuoteMeta("UPDATE projects SET acl_version = acl_version + 1, updated_at = ? WHERE project_uid = ?")).
		WithArgs(sqlmock.AnyArg(), before.uid).WillReturnResult(sqlmock.NewResult(0, 1))
	expectACLLoadLists(mock, after, "SELECT principal_uid, role FROM project_members WHERE project_uid = ?", "SELECT team_uid, access_mode, COALESCE(workspace_scope,'') FROM project_teams WHERE project_uid = ?")
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO project_acl_audit (project_uid, actor_type, actor_id, action, target_type, target_id, before_json, after_json, request_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)")).
		WithArgs(before.uid, actorType, actorID, "acl.update", "project", before.uid, sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	expectACLDetailRead(mock, after)
}

func expectACLReplaceRejected(mock sqlmock.Sqlmock, before aclHTTPState) {
	expectACLReplaceLock(mock, before)
	mock.ExpectRollback()
}

func putACLRequest(t *testing.T, mux http.Handler, st aclHTTPState, actorType, actorID, team, ifMatch, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/projects/"+st.uid+"/acl", strings.NewReader(body))
	req.Header.Set("X-Atf-Actor-Type", actorType)
	req.Header.Set("X-Atf-Actor", actorID)
	if team != "" {
		req.Header.Set("X-Atf-Team", team)
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	var out map[string]any
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("response json: %v (%s)", err, w.Body.String())
		}
	}
	return w, out
}

func aclErrorCode(body map[string]any) string {
	errObj, _ := body["error"].(map[string]any)
	code, _ := errObj["code"].(string)
	return code
}

func TestPutProjectACLVisibility(t *testing.T) {
	base := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
	}
	cases := []struct {
		name     string
		state    aclHTTPState
		caller   string
		team     string
		wantCode int
		wantErr  string
		hidden   bool
	}{
		{
			name:     "outsider is hidden",
			state:    base,
			caller:   "outsider",
			wantCode: http.StatusNotFound,
			wantErr:  "not_found",
			hidden:   true,
		},
		{
			name: "reviewer is refused",
			state: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "reviewer", Role: "reviewer"}),
			},
			caller:   "reviewer",
			wantCode: http.StatusForbidden,
			wantErr:  "not_project_admin",
		},
		{
			name: "contributor is refused",
			state: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "contributor", Role: "contributor"}),
			},
			caller:   "contributor",
			wantCode: http.StatusForbidden,
			wantErr:  "not_project_admin",
		},
		{
			name: "reader is refused",
			state: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "reader", Role: "reader"}),
			},
			caller:   "reader",
			wantCode: http.StatusForbidden,
			wantErr:  "not_project_admin",
		},
		{
			name: "team writer is refused",
			state: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
				teams:   []ACLTeam{{TeamUID: "team-rw", AccessMode: "rw"}},
			},
			caller:   "worker",
			team:     "team-rw",
			wantCode: http.StatusForbidden,
			wantErr:  "not_project_admin",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLLoadForManager(mock, tc.state)
			w, body := putACLRequest(t, mux, tc.state, "human", tc.caller, tc.team, "", `{"members":[],"teams":[]}`)
			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d, body=%s", w.Code, tc.wantCode, w.Body.String())
			}
			if code := aclErrorCode(body); code != tc.wantErr {
				t.Fatalf("error code = %q, want %q", code, tc.wantErr)
			}
			if got := w.Header().Get("X-Atf-ACL-Hidden"); (got == "1") != tc.hidden {
				t.Fatalf("hidden header = %q, want hidden=%v", got, tc.hidden)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestPutProjectACLUnknownProject(t *testing.T) {
	mux, mock, closeDB := newACLHTTPHandler(t)
	defer closeDB()
	st := aclHTTPState{uid: "missing"}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(owner_scope,''), COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(owner_team_id,'') FROM projects WHERE project_uid = ?")).
		WithArgs(st.uid).
		WillReturnRows(sqlmock.NewRows([]string{"owner_scope", "owner_type", "owner_id", "owner_team_id"}))
	w, body := putACLRequest(t, mux, st, "human", "owner", "", "", `{"members":[],"teams":[]}`)
	if w.Code != http.StatusNotFound || aclErrorCode(body) != "not_found" {
		t.Fatalf("unknown project = %d %v", w.Code, body)
	}
	if w.Header().Get("X-Atf-ACL-Hidden") != "" {
		t.Fatalf("unknown project must not set the hidden marker")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestPutProjectACLAdminProtection(t *testing.T) {
	base := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(
			ACLMember{PrincipalUID: "owner", Role: "owner"},
			ACLMember{PrincipalUID: "admin", Role: "admin"},
			ACLMember{PrincipalUID: "peer", Role: "admin"},
		),
	}
	cases := []struct {
		name string
		body string
	}{
		{
			name: "admin cannot remove peer admin",
			body: `{"members":[{"principal_uid":"owner","role":"owner"},{"principal_uid":"admin","role":"admin"}],"teams":[]}`,
		},
		{
			name: "admin cannot demote peer admin",
			body: `{"members":[{"principal_uid":"owner","role":"owner"},{"principal_uid":"admin","role":"admin"},{"principal_uid":"peer","role":"reader"}],"teams":[]}`,
		},
		{
			name: "admin cannot remove owner",
			body: `{"members":[{"principal_uid":"admin","role":"admin"},{"principal_uid":"peer","role":"admin"}],"teams":[]}`,
		},
		{
			name: "admin cannot demote owner",
			body: `{"members":[{"principal_uid":"owner","role":"reader"},{"principal_uid":"admin","role":"admin"},{"principal_uid":"peer","role":"admin"}],"teams":[]}`,
		},
		{
			name: "admin cannot promote self to owner",
			body: `{"members":[{"principal_uid":"admin","role":"owner"},{"principal_uid":"peer","role":"admin"}],"teams":[]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLLoadForManager(mock, base)
			expectACLReplaceRejected(mock, base)
			w, body := putACLRequest(t, mux, base, "human", "admin", "", "", tc.body)
			if w.Code != http.StatusForbidden || aclErrorCode(body) != "cannot_manage_peer_admin" {
				t.Fatalf("status = %d body=%v", w.Code, body)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestPutProjectACLOwnerlessAdminCannotAddOwner(t *testing.T) {
	st := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}),
	}
	mux, mock, closeDB := newACLHTTPHandler(t)
	defer closeDB()
	expectACLLoadForManager(mock, st)
	expectACLReplaceRejected(mock, st)
	w, body := putACLRequest(t, mux, st, "human", "admin", "", "", `{"members":[{"principal_uid":"admin","role":"owner"}],"teams":[]}`)
	if w.Code != http.StatusForbidden || aclErrorCode(body) != "cannot_manage_peer_admin" {
		t.Fatalf("status = %d body=%v", w.Code, body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestPutProjectACLOwnerCannotVanish(t *testing.T) {
	st := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
	}
	cases := []struct {
		name string
		body string
	}{
		{name: "remove owner", body: `{"members":[],"teams":[]}`},
		{name: "demote owner", body: `{"members":[{"principal_uid":"owner","role":"reader"}],"teams":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLLoadForManager(mock, st)
			expectACLReplaceRejected(mock, st)
			w, body := putACLRequest(t, mux, st, "human", "owner", "", "", tc.body)
			if w.Code != http.StatusConflict || aclErrorCode(body) != "last_owner" {
				t.Fatalf("status = %d body=%v", w.Code, body)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestPutProjectACLMultipleOwnersInvalid(t *testing.T) {
	st := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
	}
	mux, mock, closeDB := newACLHTTPHandler(t)
	defer closeDB()
	expectACLLoadForManager(mock, st)
	w, body := putACLRequest(t, mux, st, "human", "owner", "", "",
		`{"members":[{"principal_uid":"owner","role":"owner"},{"principal_uid":"owner2","role":"owner"}],"teams":[]}`)
	if w.Code != http.StatusBadRequest || aclErrorCode(body) != "invalid_acl" {
		t.Fatalf("status = %d body=%v", w.Code, body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestPutProjectACLValidOwnerAndAdminUpdates(t *testing.T) {
	cases := []struct {
		name      string
		before    aclHTTPState
		after     aclHTTPState
		caller    string
		body      string
		wantCount float64
		wantOwner string
	}{
		{
			name: "owner adds reader",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "reader", Role: "reader"}),
			},
			caller:    "owner",
			body:      `{"members":[{"principal_uid":"owner","role":"owner"},{"principal_uid":"reader","role":"reader"}],"teams":[]}`,
			wantCount: 2,
			wantOwner: "owner",
		},
		{
			name: "admin adds reader",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "reader", Role: "reader"}),
			},
			caller:    "admin",
			body:      `{"members":[{"principal_uid":"owner","role":"owner"},{"principal_uid":"admin","role":"admin"},{"principal_uid":"reader","role":"reader"}],"teams":[]}`,
			wantCount: 3,
			wantOwner: "owner",
		},
		{
			name: "admin adds new admin",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "newadmin", Role: "admin"}),
			},
			caller:    "admin",
			body:      `{"members":[{"principal_uid":"owner","role":"owner"},{"principal_uid":"admin","role":"admin"},{"principal_uid":"newadmin","role":"admin"}],"teams":[]}`,
			wantCount: 3,
			wantOwner: "owner",
		},
		{
			name: "owner transfers to replacement",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner2", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner2", Role: "owner"}, ACLMember{PrincipalUID: "owner", Role: "admin"}),
			},
			caller:    "owner",
			body:      `{"members":[{"principal_uid":"owner2","role":"owner"},{"principal_uid":"owner","role":"admin"}],"teams":[]}`,
			wantCount: 2,
			wantOwner: "owner2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLLoadForManager(mock, tc.before)
			expectACLReplaceSuccess(mock, tc.before, tc.after, "human", tc.caller)
			w, body := putACLRequest(t, mux, tc.before, "human", tc.caller, "", "", tc.body)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d body=%v", w.Code, body)
			}
			if v, _ := body["acl_version"].(float64); v != 2 {
				t.Fatalf("acl_version = %v, want 2", body["acl_version"])
			}
			if ms, _ := body["members"].([]any); float64(len(ms)) != tc.wantCount {
				t.Fatalf("members = %v, want %d", body["members"], int(tc.wantCount))
			}
			if got, _ := body["owner_id"].(string); got != tc.wantOwner {
				t.Fatalf("owner_id = %q, want %q", got, tc.wantOwner)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestPutProjectACLOwnerlessLegacyAllowed(t *testing.T) {
	cases := []struct {
		name  string
		after aclHTTPState
		body  string
	}{
		{
			name: "stays ownerless",
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "member", Role: "reader"}),
			},
			body: `{"members":[{"principal_uid":"admin","role":"admin"},{"principal_uid":"member","role":"reader"}],"teams":[]}`,
		},
		{
			name: "gains an owner",
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "owner", Role: "owner"}),
			},
			body: `{"members":[{"principal_uid":"admin","role":"admin"},{"principal_uid":"owner","role":"owner"}],"teams":[]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := aclHTTPState{
				uid: "proj-acl", ownerScope: "team", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}),
			}
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLReplaceSuccess(mock, before, tc.after, "system", "controller")
			w, body := putACLRequest(t, mux, before, "system", "controller", "", "", tc.body)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d body=%v", w.Code, body)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestPutProjectACLReplacementSyncsProjectOwner(t *testing.T) {
	before := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}),
	}
	after := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "new-owner", version: 2,
		members: membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "new-owner", Role: "owner"}),
	}
	mux, mock, closeDB := newACLHTTPHandler(t)
	defer closeDB()
	expectACLReplaceSuccess(mock, before, after, "system", "controller")
	w, body := putACLRequest(t, mux, before, "system", "controller", "", "",
		`{"members":[{"principal_uid":"admin","role":"admin"},{"principal_uid":"new-owner","role":"owner"}],"teams":[]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%v", w.Code, body)
	}
	if got, _ := body["owner_id"].(string); got != "new-owner" {
		t.Fatalf("owner_id = %q, want %q", got, "new-owner")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// TestPutProjectACLOwnerHumanValidationGap pins the intentional current
// limitation: ACLMember carries no principal_type and the service has no
// stable Human projection mapping, so any non-empty principal string can be
// stored as owner. Once that projection is available this test must become an
// owner_must_be_human rejection test.
func TestPutProjectACLOwnerHumanValidationGap(t *testing.T) {
	before := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}),
	}
	after := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "worker-principal", version: 2,
		members: membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "worker-principal", Role: "owner"}),
	}
	mux, mock, closeDB := newACLHTTPHandler(t)
	defer closeDB()
	expectACLReplaceSuccess(mock, before, after, "system", "controller")
	w, body := putACLRequest(t, mux, before, "system", "controller", "", "",
		`{"members":[{"principal_uid":"admin","role":"admin"},{"principal_uid":"worker-principal","role":"owner"}],"teams":[]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("owner-human validation is still intentionally absent; status = %d body=%v", w.Code, body)
	}
	if got, _ := body["owner_id"].(string); got != "worker-principal" {
		t.Fatalf("owner_id = %q, want %q", got, "worker-principal")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestPutProjectACLNoOpAndIfMatch(t *testing.T) {
	st := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
	}
	body := `{"members":[{"principal_uid":"owner","role":"owner"}],"teams":[]}`
	etag := (&ProjectACLDetail{
		ProjectUID: st.uid, OwnerType: st.ownerType, OwnerID: st.ownerID,
		ACLVersion: st.version, Members: st.members, Teams: []ACLTeam{},
	}).ACLETag()

	noopCases := []struct {
		name    string
		ifMatch string
	}{
		{name: "no-op without If-Match"},
		{name: "no-op with matching If-Match", ifMatch: etag},
	}
	for _, tc := range noopCases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLLoadForManager(mock, st)
			expectACLReplaceLock(mock, st)
			mock.ExpectCommit()
			expectACLDetailRead(mock, st)
			w, resp := putACLRequest(t, mux, st, "human", "owner", "", tc.ifMatch, body)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d body=%v", w.Code, resp)
			}
			if v, _ := resp["acl_version"].(float64); v != 1 {
				t.Fatalf("no-op acl_version = %v, want 1", resp["acl_version"])
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}

	staleCases := []struct {
		name string
		body string
	}{
		{name: "changed ACL with stale If-Match", body: `{"members":[{"principal_uid":"owner","role":"owner"},{"principal_uid":"reader","role":"reader"}],"teams":[]}`},
		{name: "no-op with stale If-Match", body: body},
	}
	for _, tc := range staleCases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLLoadForManager(mock, st)
			expectACLReplaceLock(mock, st)
			mock.ExpectRollback()
			w, resp := putACLRequest(t, mux, st, "human", "owner", "", `"stale-etag"`, tc.body)
			if w.Code != http.StatusPreconditionFailed || aclErrorCode(resp) != "acl_precondition_failed" {
				t.Fatalf("status = %d body=%v", w.Code, resp)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}
