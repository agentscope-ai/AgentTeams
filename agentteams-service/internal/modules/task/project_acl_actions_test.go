package task

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func doACLRequest(t *testing.T, mux http.Handler, method, path, actorType, actorID, team, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Atf-Actor-Type", actorType)
	req.Header.Set("X-Atf-Actor", actorID)
	if team != "" {
		req.Header.Set("X-Atf-Team", team)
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

func doACLRequestIfMatch(t *testing.T, mux http.Handler, method, path, actorType, actorID, team, body, ifMatch string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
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

func aclPath(st aclHTTPState, suffix string) string {
	return "/internal/v1/projects/" + st.uid + "/acl" + suffix
}

func TestPostProjectACLSuccess(t *testing.T) {
	cases := []struct {
		name        string
		before      aclHTTPState
		after       aclHTTPState
		caller      string
		body        string
		wantMembers int
		wantTeams   int
	}{
		{
			name: "owner invites reviewer",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
			},
			caller:      "owner",
			body:        `{"principal_type":"human","principal_uid":"rev","role":"reviewer"}`,
			wantMembers: 2,
		},
		{
			name: "admin assigns new admin",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "newadmin", Role: "admin"}),
			},
			caller:      "admin",
			body:        `{"principal_type":"human","principal_uid":"newadmin","role":"admin"}`,
			wantMembers: 3,
		},
		{
			name: "owner invites team with member exception",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "h1", Role: "reader"}),
				teams:   []ACLTeam{{TeamUID: "team-1", AccessMode: "rw", WorkspaceScope: "workstreams/team-1/"}},
			},
			caller:      "owner",
			body:        `{"principal_type":"team","principal_uid":"team-1","access_mode":"rw","workspace_scope":"workstreams/team-1/","member_roles":[{"human_uid":"h1","role":"reader"}]}`,
			wantMembers: 2,
			wantTeams:   1,
		},
		{
			name: "team invite defaults to ro and team scope",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
				teams:   []ACLTeam{{TeamUID: "team-2", AccessMode: "ro", WorkspaceScope: "workstreams/team-2/"}},
			},
			caller:      "owner",
			body:        `{"principal_type":"team","principal_uid":"team-2"}`,
			wantMembers: 1,
			wantTeams:   1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLLoadForManager(mock, tc.before)
			expectACLReplaceSuccessAction(mock, tc.before, tc.after, "human", tc.caller, "acl.invite")
			w, body := doACLRequest(t, mux, http.MethodPost, aclPath(tc.before, ""), "human", tc.caller, "", tc.body)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d body=%v", w.Code, body)
			}
			if v, _ := body["acl_version"].(float64); v != 2 {
				t.Fatalf("acl_version = %v, want 2", body["acl_version"])
			}
			if ms, _ := body["members"].([]any); len(ms) != tc.wantMembers {
				t.Fatalf("members = %v, want %d", body["members"], tc.wantMembers)
			}
			if ts, _ := body["teams"].([]any); len(ts) != tc.wantTeams {
				t.Fatalf("teams = %v, want %d", body["teams"], tc.wantTeams)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestPostProjectACLErrors(t *testing.T) {
	base := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
	}
	withAdmin := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}),
	}
	withReviewer := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "reviewer", Role: "reviewer"}),
	}
	ownerlessAdmin := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "admin", Role: "admin"}),
	}
	cases := []struct {
		name       string
		state      aclHTTPState
		caller     string
		body       string
		wantStatus int
		wantCode   string
		wantHidden bool
		tx         bool
	}{
		{
			name: "outsider is hidden", state: base, caller: "outsider",
			body:       `{"principal_type":"human","principal_uid":"rev","role":"reviewer"}`,
			wantStatus: http.StatusNotFound, wantCode: "not_found", wantHidden: true,
		},
		{
			name: "reviewer is refused", state: withReviewer, caller: "reviewer",
			body:       `{"principal_type":"human","principal_uid":"rev2","role":"reviewer"}`,
			wantStatus: http.StatusForbidden, wantCode: "not_project_admin",
		},
		{
			name: "invalid principal type", state: base, caller: "owner",
			body:       `{"principal_type":"robot","principal_uid":"x","role":"reader"}`,
			wantStatus: http.StatusBadRequest, wantCode: "invalid_acl",
		},
		{
			name: "team role forbidden", state: base, caller: "owner",
			body:       `{"principal_type":"team","principal_uid":"team-1","role":"admin","access_mode":"rw"}`,
			wantStatus: http.StatusUnprocessableEntity, wantCode: "team_role_forbidden",
		},
		{
			name: "invite_to_room true rejected", state: base, caller: "owner",
			body:       `{"principal_type":"human","principal_uid":"h1","role":"reader","invite_to_room":true}`,
			wantStatus: http.StatusBadRequest, wantCode: "invalid_request",
		},
		{
			name: "invalid human role", state: base, caller: "owner",
			body:       `{"principal_type":"human","principal_uid":"h1","role":"wizard"}`,
			wantStatus: http.StatusBadRequest, wantCode: "invalid_acl",
		},
		{
			name: "admin cannot invite owner", state: ownerlessAdmin, caller: "admin",
			body:       `{"principal_type":"human","principal_uid":"new-owner","role":"owner"}`,
			wantStatus: http.StatusForbidden, wantCode: "cannot_manage_peer_admin", tx: true,
		},
		{
			name: "invite second owner invalid", state: base, caller: "owner",
			body:       `{"principal_type":"human","principal_uid":"owner2","role":"owner"}`,
			wantStatus: http.StatusBadRequest, wantCode: "invalid_acl", tx: true,
		},
		{
			name: "admin cannot alter owner via invite", state: withAdmin, caller: "admin",
			body:       `{"principal_type":"human","principal_uid":"owner","role":"reader"}`,
			wantStatus: http.StatusForbidden, wantCode: "cannot_manage_peer_admin", tx: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLLoadForManager(mock, tc.state)
			if tc.tx {
				expectACLReplaceRejected(mock, tc.state)
			}
			w, body := doACLRequest(t, mux, http.MethodPost, aclPath(tc.state, ""), "human", tc.caller, "", tc.body)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body=%v", w.Code, tc.wantStatus, body)
			}
			if code := aclErrorCode(body); code != tc.wantCode {
				t.Fatalf("code = %q, want %q", code, tc.wantCode)
			}
			if gotHidden := w.Header().Get("X-Atf-ACL-Hidden") == "1"; gotHidden != tc.wantHidden {
				t.Fatalf("hidden = %v, want %v", gotHidden, tc.wantHidden)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestPatchProjectACLSuccess(t *testing.T) {
	cases := []struct {
		name        string
		before      aclHTTPState
		after       aclHTTPState
		caller      string
		path        string
		body        string
		wantMembers int
		wantTeams   int
	}{
		{
			name: "owner promotes reviewer to admin",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "rev", Role: "admin"}),
			},
			caller: "owner", path: "/human/rev", body: `{"role":"admin"}`,
			wantMembers: 2,
		},
		{
			name: "owner demotes admin",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "reviewer"}),
			},
			caller: "owner", path: "/human/admin", body: `{"role":"reviewer"}`,
			wantMembers: 2,
		},
		{
			name: "admin assigns new admin",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "rev", Role: "admin"}),
			},
			caller: "admin", path: "/human/rev", body: `{"role":"admin"}`,
			wantMembers: 3,
		},
		{
			name: "owner changes team access mode and scope",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
				teams:   []ACLTeam{{TeamUID: "team-1", AccessMode: "rw", WorkspaceScope: "workstreams/team-1/"}},
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
				teams:   []ACLTeam{{TeamUID: "team-1", AccessMode: "ro", WorkspaceScope: "workstreams/team-1/new/"}},
			},
			caller: "owner", path: "/team/team-1", body: `{"access_mode":"ro","workspace_scope":"workstreams/team-1/new/"}`,
			wantMembers: 1, wantTeams: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLLoadForManager(mock, tc.before)
			expectACLReplaceSuccessAction(mock, tc.before, tc.after, "human", tc.caller, "acl.update")
			w, body := doACLRequest(t, mux, http.MethodPatch, aclPath(tc.before, tc.path), "human", tc.caller, "", tc.body)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d body=%v", w.Code, body)
			}
			if ms, _ := body["members"].([]any); len(ms) != tc.wantMembers {
				t.Fatalf("members = %v, want %d", body["members"], tc.wantMembers)
			}
			if ts, _ := body["teams"].([]any); len(ts) != tc.wantTeams {
				t.Fatalf("teams = %v, want %d", body["teams"], tc.wantTeams)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestPatchProjectACLErrors(t *testing.T) {
	base := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
	}
	withAdmin := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "peer", Role: "admin"}),
	}
	cases := []struct {
		name       string
		state      aclHTTPState
		caller     string
		path       string
		body       string
		wantStatus int
		wantCode   string
		tx         bool
	}{
		{
			name: "outsider is hidden", state: base, caller: "outsider", path: "/human/rev", body: `{"role":"reader"}`,
			wantStatus: http.StatusNotFound, wantCode: "not_found",
		},
		{
			name: "reviewer is refused", state: aclHTTPState{uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "reviewer", Role: "reviewer"})},
			caller: "reviewer", path: "/human/rev", body: `{"role":"reader"}`,
			wantStatus: http.StatusForbidden, wantCode: "not_project_admin",
		},
		{
			name: "admin cannot alter owner", state: withAdmin, caller: "admin", path: "/human/owner", body: `{"role":"reader"}`,
			wantStatus: http.StatusForbidden, wantCode: "cannot_manage_peer_admin", tx: true,
		},
		{
			name: "admin cannot alter peer admin", state: withAdmin, caller: "admin", path: "/human/peer", body: `{"role":"reviewer"}`,
			wantStatus: http.StatusForbidden, wantCode: "cannot_manage_peer_admin", tx: true,
		},
		{
			name: "owner cannot demote last owner", state: base, caller: "owner", path: "/human/owner", body: `{"role":"admin"}`,
			wantStatus: http.StatusConflict, wantCode: "last_owner", tx: true,
		},
		{
			name: "missing member", state: base, caller: "owner", path: "/human/missing", body: `{"role":"reader"}`,
			wantStatus: http.StatusNotFound, wantCode: "not_found", tx: true,
		},
		{
			name: "team role forbidden", state: base, caller: "owner", path: "/team/team-1", body: `{"role":"admin"}`,
			wantStatus: http.StatusUnprocessableEntity, wantCode: "team_role_forbidden",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLLoadForManager(mock, tc.state)
			if tc.tx {
				expectACLReplaceRejected(mock, tc.state)
			}
			w, body := doACLRequest(t, mux, http.MethodPatch, aclPath(tc.state, tc.path), "human", tc.caller, "", tc.body)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body=%v", w.Code, tc.wantStatus, body)
			}
			if code := aclErrorCode(body); code != tc.wantCode {
				t.Fatalf("code = %q, want %q", code, tc.wantCode)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestDeleteProjectACLSuccess(t *testing.T) {
	cases := []struct {
		name      string
		before    aclHTTPState
		after     aclHTTPState
		caller    string
		path      string
		wantCount int
	}{
		{
			name: "owner removes reviewer",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
			},
			caller: "owner", path: "/human/rev", wantCount: 1,
		},
		{
			name: "owner removes admin",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
			},
			caller: "owner", path: "/human/admin", wantCount: 1,
		},
		{
			name: "admin removes reviewer",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}),
			},
			caller: "admin", path: "/human/rev", wantCount: 2,
		},
		{
			name: "owner removes team",
			before: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
				teams:   []ACLTeam{{TeamUID: "team-1", AccessMode: "rw", WorkspaceScope: "workstreams/team-1/"}},
			},
			after: aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
			},
			caller: "owner", path: "/team/team-1", wantCount: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLLoadForManager(mock, tc.before)
			expectACLReplaceSuccessAction(mock, tc.before, tc.after, "human", tc.caller, "acl.remove")
			w, body := doACLRequest(t, mux, http.MethodDelete, aclPath(tc.before, tc.path), "human", tc.caller, "", "")
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d body=%v", w.Code, body)
			}
			if ms, _ := body["members"].([]any); len(ms) != tc.wantCount {
				t.Fatalf("members = %v, want %d", body["members"], tc.wantCount)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestDeleteProjectACLErrors(t *testing.T) {
	base := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
	}
	withAdmin := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}, ACLMember{PrincipalUID: "peer", Role: "admin"}),
	}
	cases := []struct {
		name       string
		state      aclHTTPState
		caller     string
		path       string
		wantStatus int
		wantCode   string
		tx         bool
	}{
		{
			name: "outsider is hidden", state: base, caller: "outsider", path: "/human/rev",
			wantStatus: http.StatusNotFound, wantCode: "not_found",
		},
		{
			name: "reviewer is refused", state: aclHTTPState{uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "reviewer", Role: "reviewer"})},
			caller: "reviewer", path: "/human/rev",
			wantStatus: http.StatusForbidden, wantCode: "not_project_admin",
		},
		{
			name: "admin cannot remove owner", state: withAdmin, caller: "admin", path: "/human/owner",
			wantStatus: http.StatusForbidden, wantCode: "cannot_manage_peer_admin", tx: true,
		},
		{
			name: "admin cannot remove peer admin", state: withAdmin, caller: "admin", path: "/human/peer",
			wantStatus: http.StatusForbidden, wantCode: "cannot_manage_peer_admin", tx: true,
		},
		{
			name: "owner cannot remove last owner", state: base, caller: "owner", path: "/human/owner",
			wantStatus: http.StatusConflict, wantCode: "last_owner", tx: true,
		},
		{
			name: "missing target", state: base, caller: "owner", path: "/human/missing",
			wantStatus: http.StatusNotFound, wantCode: "not_found", tx: true,
		},
		{
			name: "invalid principal type", state: base, caller: "owner", path: "/robot/x",
			wantStatus: http.StatusBadRequest, wantCode: "invalid_acl",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLLoadForManager(mock, tc.state)
			if tc.tx {
				expectACLReplaceRejected(mock, tc.state)
			}
			w, body := doACLRequest(t, mux, http.MethodDelete, aclPath(tc.state, tc.path), "human", tc.caller, "", "")
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body=%v", w.Code, tc.wantStatus, body)
			}
			if code := aclErrorCode(body); code != tc.wantCode {
				t.Fatalf("code = %q, want %q", code, tc.wantCode)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestTransferProjectOwner(t *testing.T) {
	before := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "new-owner", Role: "admin"}),
	}
	after := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "new-owner", version: 2,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "admin"}, ACLMember{PrincipalUID: "new-owner", Role: "owner"}),
	}
	mux, mock, closeDB := newACLHTTPHandler(t)
	defer closeDB()
	expectACLLoadForManager(mock, before)
	expectACLReplaceSuccessAction(mock, before, after, "human", "owner", "acl.transfer")
	w, body := doACLRequest(t, mux, http.MethodPost, aclPath(before, "/transfer-owner"), "human", "owner", "", `{"principal_uid":"new-owner"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%v", w.Code, body)
	}
	if got, _ := body["owner_id"].(string); got != "new-owner" {
		t.Fatalf("owner_id = %q, want new-owner", got)
	}
	roles := map[string]string{}
	if ms, _ := body["members"].([]any); len(ms) == 2 {
		for _, item := range ms {
			m, _ := item.(map[string]any)
			uid, _ := m["principal_uid"].(string)
			role, _ := m["role"].(string)
			roles[uid] = role
		}
	}
	if roles["owner"] != "admin" || roles["new-owner"] != "owner" {
		t.Fatalf("roles after transfer = %v", roles)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestTransferProjectOwnerErrors(t *testing.T) {
	base := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "admin", Role: "admin"}),
	}
	cases := []struct {
		name       string
		callerType string
		caller     string
		body       string
		wantStatus int
		wantCode   string
		tx         bool
	}{
		{
			name: "admin cannot transfer", callerType: "human", caller: "admin", body: `{"principal_uid":"admin"}`,
			wantStatus: http.StatusForbidden, wantCode: "not_project_admin",
		},
		{
			name: "outsider is hidden", callerType: "human", caller: "outsider", body: `{"principal_uid":"admin"}`,
			wantStatus: http.StatusNotFound, wantCode: "not_found",
		},
		{
			name: "system is not an owner", callerType: "system", caller: "controller", body: `{"principal_uid":"admin"}`,
			wantStatus: http.StatusForbidden, wantCode: "not_project_admin",
		},
		{
			name: "new owner must be a direct member", callerType: "human", caller: "owner", body: `{"principal_uid":"missing"}`,
			wantStatus: http.StatusBadRequest, wantCode: "invalid_acl", tx: true,
		},
		{
			name: "new owner must be human", callerType: "human", caller: "owner", body: `{"principal_type":"team","principal_uid":"admin"}`,
			wantStatus: http.StatusBadRequest, wantCode: "invalid_acl",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			if tc.callerType == "system" {
				// AuthorizeOwner refuses the system actor before any ACL load.
			} else {
				expectACLLoadForManager(mock, base)
				if tc.tx {
					expectACLReplaceRejected(mock, base)
				}
			}
			w, body := doACLRequest(t, mux, http.MethodPost, aclPath(base, "/transfer-owner"), tc.callerType, tc.caller, "", tc.body)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body=%v", w.Code, tc.wantStatus, body)
			}
			if code := aclErrorCode(body); code != tc.wantCode {
				t.Fatalf("code = %q, want %q", code, tc.wantCode)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestLeaveProjectACL(t *testing.T) {
	for _, role := range []string{"reviewer", "contributor", "reader", "admin"} {
		t.Run("direct "+role+" leaves", func(t *testing.T) {
			before := aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "leaver", Role: role}),
			}
			after := aclHTTPState{
				uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
				members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
			}
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			expectACLReplaceSuccessAction(mock, before, after, "human", "leaver", "acl.leave")
			w, body := doACLRequest(t, mux, http.MethodPost, aclPath(before, "/leave"), "human", "leaver", "", "")
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d body=%v", w.Code, body)
			}
			if ms, _ := body["members"].([]any); len(ms) != 1 {
				t.Fatalf("members = %v, want owner only", body["members"])
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}

	t.Run("owner must transfer first", func(t *testing.T) {
		before := aclHTTPState{
			uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
			members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
		}
		mux, mock, closeDB := newACLHTTPHandler(t)
		defer closeDB()
		expectACLReplaceRejected(mock, before)
		w, body := doACLRequest(t, mux, http.MethodPost, aclPath(before, "/leave"), "human", "owner", "", "")
		if w.Code != http.StatusConflict || aclErrorCode(body) != "owner_transfer_required" {
			t.Fatalf("status = %d body=%v", w.Code, body)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("outsider is hidden", func(t *testing.T) {
		before := aclHTTPState{
			uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
			members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
		}
		mux, mock, closeDB := newACLHTTPHandler(t)
		defer closeDB()
		expectACLReplaceRejected(mock, before)
		w, body := doACLRequest(t, mux, http.MethodPost, aclPath(before, "/leave"), "human", "outsider", "", "")
		if w.Code != http.StatusNotFound || aclErrorCode(body) != "not_found" {
			t.Fatalf("status = %d body=%v", w.Code, body)
		}
		if w.Header().Get("X-Atf-ACL-Hidden") != "1" {
			t.Fatalf("hidden header = %q", w.Header().Get("X-Atf-ACL-Hidden"))
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("team-derived contributor is a no-op", func(t *testing.T) {
		before := aclHTTPState{
			uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
			members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
			teams:   []ACLTeam{{TeamUID: "team-rw", AccessMode: "rw", WorkspaceScope: "workstreams/team-rw/"}},
		}
		mux, mock, closeDB := newACLHTTPHandler(t)
		defer closeDB()
		expectACLReplaceLock(mock, before)
		mock.ExpectCommit()
		expectACLDetailRead(mock, before)
		w, body := doACLRequest(t, mux, http.MethodPost, aclPath(before, "/leave"), "human", "team-member", "team-rw", "")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%v", w.Code, body)
		}
		if v, _ := body["acl_version"].(float64); v != 1 {
			t.Fatalf("no-op acl_version = %v, want 1", body["acl_version"])
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}

func TestACLActionIfMatchStaleRejectsAllActions(t *testing.T) {
	base := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(
			ACLMember{PrincipalUID: "owner", Role: "owner"},
			ACLMember{PrincipalUID: "admin", Role: "admin"},
			ACLMember{PrincipalUID: "leaver", Role: "contributor"},
		),
	}
	cases := []struct {
		name    string
		method  string
		path    string
		caller  string
		body    string
		preauth bool
	}{
		{name: "post invite", method: http.MethodPost, path: aclPath(base, ""), caller: "owner", body: `{"principal_type":"human","principal_uid":"rev","role":"reviewer"}`, preauth: true},
		{name: "patch role", method: http.MethodPatch, path: aclPath(base, "/human/admin"), caller: "owner", body: `{"role":"reviewer"}`, preauth: true},
		{name: "delete member", method: http.MethodDelete, path: aclPath(base, "/human/admin"), caller: "owner", body: "", preauth: true},
		{name: "transfer owner", method: http.MethodPost, path: aclPath(base, "/transfer-owner"), caller: "owner", body: `{"principal_uid":"admin"}`, preauth: true},
		{name: "leave", method: http.MethodPost, path: aclPath(base, "/leave"), caller: "leaver", body: "", preauth: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux, mock, closeDB := newACLHTTPHandler(t)
			defer closeDB()
			if tc.preauth {
				expectACLLoadForManager(mock, base)
			}
			expectACLReplaceLock(mock, base)
			mock.ExpectRollback()
			w, body := doACLRequestIfMatch(t, mux, tc.method, tc.path, "human", tc.caller, "", tc.body, "acl-999")
			if w.Code != http.StatusPreconditionFailed {
				t.Fatalf("status = %d, want 412, body=%v", w.Code, body)
			}
			if code := aclErrorCode(body); code != "acl_precondition_failed" {
				t.Fatalf("code = %q, want precondition_failed", code)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

func TestACLActionIfMatchCurrentAllowsInvite(t *testing.T) {
	before := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 1,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}),
	}
	after := aclHTTPState{
		uid: "proj-acl", ownerScope: "team", ownerType: "human", ownerID: "owner", version: 2,
		members: membersOf(ACLMember{PrincipalUID: "owner", Role: "owner"}, ACLMember{PrincipalUID: "rev", Role: "reviewer"}),
	}
	mux, mock, closeDB := newACLHTTPHandler(t)
	defer closeDB()
	expectACLLoadForManager(mock, before)
	expectACLReplaceSuccessAction(mock, before, after, "human", "owner", "acl.invite")
	w, body := doACLRequestIfMatch(t, mux, http.MethodPost, aclPath(before, ""), "human", "owner", "", `{"principal_type":"human","principal_uid":"rev","role":"reviewer"}`, "acl-1")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%v", w.Code, body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
