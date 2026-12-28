package task

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// projectRowQueryUID / projectRowQueryKey are the GetProjectByRef row
// selects (projectColumnsRoom, L1): uid pass, then key pass on a miss.
const projectRowQueryUID = "SELECT project_uid, project_key, owner_scope, COALESCE(owner_team_id, ''), name, status, created_by_type, created_by_id, pause_sources_json, version, created_at, updated_at, COALESCE(metadata_json, '{}'), COALESCE(origin_room_id, '') FROM projects WHERE project_uid = ?"
const projectRowQueryKey = "SELECT project_uid, project_key, owner_scope, COALESCE(owner_team_id, ''), name, status, created_by_type, created_by_id, pause_sources_json, version, created_at, updated_at, COALESCE(metadata_json, '{}'), COALESCE(origin_room_id, '') FROM projects WHERE project_key = ?"

// projectAliasQuery is the work.project_aliases fallback GetProjectByRef runs
// after the uid and key passes both miss (legacy alias read path).
const projectAliasQuery = "SELECT project_uid FROM project_aliases WHERE alias_key = ?"

// expectProjectAliasMiss mocks the alias fallback answering "no alias".
func expectProjectAliasMiss(mock sqlmock.Sqlmock, ref string) {
	mock.ExpectQuery(regexp.QuoteMeta(projectAliasQuery)).
		WithArgs(ref).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}))
}

var projectRowCols = []string{
	"project_uid", "project_key", "owner_scope", "owner_team_id", "name", "status",
	"created_by_type", "created_by_id", "pause_sources_json", "version", "created_at", "updated_at",
	"metadata_json", "origin_room_id",
}

// TestGetProjectEnforcesReadACL verifies GET /projects/{uid} is read-gated by
// the project ACL matrix (P0-10): members/viewers/owners read, outsiders are
// denied. L1 order: the row is resolved first (uid pass of
// GetProjectByRef), then the ACL loads owner/members/teams on the resolved
// uid; the resolved row is served without a second fetch.
func TestGetProjectEnforcesReadACL(t *testing.T) {
	const uid = "prj-t"
	cases := []struct {
		name     string
		ctype    string
		cid      string
		team     string
		role     string // member row role for cid; "" = no membership
		teamMode string // project_teams access_mode for team; "" = no grant
		want     int
	}{
		{name: "system actor reads", ctype: "system", cid: "svc-x", want: http.StatusOK},
		{name: "legacy member reads", ctype: "human", cid: "h-m", role: "member", want: http.StatusOK},
		{name: "legacy viewer reads", ctype: "human", cid: "h-v", role: "viewer", want: http.StatusOK},
		{name: "owner team without grant is hidden", ctype: "human", cid: "h-t", team: "team-1", want: http.StatusNotFound},
		{name: "team rw grant contributes read", ctype: "human", cid: "h-rw", team: "team-rw", teamMode: "rw", want: http.StatusOK},
		{name: "team ro grant reads", ctype: "human", cid: "h-ro", team: "team-ro", teamMode: "ro", want: http.StatusOK},
		{name: "foreign team grant is hidden", ctype: "human", cid: "h-o", team: "team-other", want: http.StatusNotFound},
		{name: "outsider denied", ctype: "human", cid: "h-o", want: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
			mux := http.NewServeMux()
			h.RegisterAt(mux, "/internal/v1")

			now := time.Now()
			// L1 order: GetProjectByRef resolves the row first (uid
			// pass); the COALESCE expressions guarantee non-NULL, so
			// origin_room_id is emulated as "". Then Authorize loads the
			// project ACL (owner row, members, teams) on the resolved uid;
			// the row is served without a second fetch.
			mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryUID)).
				WithArgs(uid).
				WillReturnRows(sqlmock.NewRows(projectRowCols).
					AddRow(uid, "key-t", "team", "team-1", "name-t", "active", "team", "", []byte{}, int64(1), now, now, []byte("{}"), ""))
			mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(owner_scope,''), COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(owner_team_id,'') FROM projects WHERE project_uid = ?")).
				WithArgs(uid).
				WillReturnRows(sqlmock.NewRows([]string{"owner_scope", "owner_type", "owner_id", "owner_team_id"}).AddRow("team", "team", "", "team-1"))
			mrows := sqlmock.NewRows([]string{"principal_uid", "role"})
			if tc.role != "" {
				mrows.AddRow(tc.cid, tc.role)
			}
			mock.ExpectQuery(regexp.QuoteMeta("SELECT principal_uid, role FROM project_members WHERE project_uid = ?")).
				WithArgs(uid).
				WillReturnRows(mrows)
			trows := sqlmock.NewRows([]string{"team_uid", "access_mode"})
			if tc.teamMode != "" {
				trows.AddRow(tc.team, tc.teamMode)
			}
			mock.ExpectQuery(regexp.QuoteMeta("SELECT team_uid, access_mode FROM project_teams WHERE project_uid = ?")).
				WithArgs(uid).
				WillReturnRows(trows)

			req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/"+uid, nil)
			req.Header.Set("X-Atf-Actor-Type", tc.ctype)
			req.Header.Set("X-Atf-Actor", tc.cid)
			if tc.team != "" {
				req.Header.Set("X-Atf-Team", tc.team)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("want %d, got %d, body=%s", tc.want, w.Code, w.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

// TestGetProjectUnknownReturns404 pins the unknown-project semantics for the
// ACL-gated metadata read: authorization stays closed, but the handler
// surfaces 404 not_found (not 403) so API callers can distinguish "does not
// exist" from "denied" - matching the pre-ACL gateway contract.
func TestGetProjectUnknownReturns404(t *testing.T) {
	cases := []struct {
		name  string
		ctype string
		cid   string
	}{
		{name: "system actor", ctype: "system", cid: "svc-x"},
		{name: "outsider", ctype: "human", cid: "h-o"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
			mux := http.NewServeMux()
			h.RegisterAt(mux, "/internal/v1")
			// L1 order: GetProjectByRef probes the uid pass first, then
			// the key pass on a miss; unknown on both => 404 without any
			// ACL load.
			mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryUID)).
				WithArgs("zz-miss").
				WillReturnRows(sqlmock.NewRows(projectRowCols))
			mock.ExpectQuery(regexp.QuoteMeta(projectRowQueryKey)).
				WithArgs("zz-miss").
				WillReturnRows(sqlmock.NewRows(projectRowCols))
			expectProjectAliasMiss(mock, "zz-miss")
			req := httptest.NewRequest(http.MethodGet, "/internal/v1/projects/zz-miss", nil)
			req.Header.Set("X-Atf-Actor-Type", tc.ctype)
			req.Header.Set("X-Atf-Actor", tc.cid)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusNotFound {
				t.Fatalf("want 404, got %d, body=%s", w.Code, w.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

// TestAuthorizeCreateProjectF1 pins the F1 creation rule (user ruling
// 2026-11-21): admin (system) and Manager may create anywhere (a Manager even
// without a team); a team leader may create for their own team (or with no
// owner team, which defaults to the caller's team); any actor may create for
// the team they belong to; a worker without a team (or for another team) is
// denied.
func TestAuthorizeCreateProjectF1(t *testing.T) {
	e := &ACLEvaluator{}
	cases := []struct {
		name        string
		caller      Caller
		ownerTeamID string
		wantErr     bool
	}{
		{name: "admin (system) always allowed", caller: Caller{ActorType: "system", ActorID: "svc"}, ownerTeamID: "t-x", wantErr: false},
		{name: "manager without team allowed (F1)", caller: Caller{ActorType: "manager", ActorID: "mgr"}, ownerTeamID: "", wantErr: false},
		{name: "manager with owner team allowed (F1)", caller: Caller{ActorType: "manager", ActorID: "mgr"}, ownerTeamID: "t-x", wantErr: false},
		{name: "team-leader own team allowed (F1)", caller: Caller{ActorType: "team-leader", ActorID: "l1", TeamUID: "t1"}, ownerTeamID: "t1", wantErr: false},
		{name: "team-leader no owner defaults to own (F1)", caller: Caller{ActorType: "team-leader", ActorID: "l1", TeamUID: "t1"}, ownerTeamID: "", wantErr: false},
		{name: "team-leader other team denied", caller: Caller{ActorType: "team-leader", ActorID: "l1", TeamUID: "t1"}, ownerTeamID: "t-other", wantErr: true},
		{name: "human member own team allowed (compat)", caller: Caller{ActorType: "human", ActorID: "h1", TeamUID: "t1"}, ownerTeamID: "t1", wantErr: false},
		{name: "worker without team denied", caller: Caller{ActorType: "worker", ActorID: "w1", TeamUID: ""}, ownerTeamID: "", wantErr: true},
		{name: "worker other team denied", caller: Caller{ActorType: "worker", ActorID: "w1", TeamUID: "t1"}, ownerTeamID: "t-other", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := e.AuthorizeCreateProject(tc.caller, tc.ownerTeamID)
			if (err != nil) != tc.wantErr {
				t.Fatalf("wantErr=%v, got err=%v", tc.wantErr, err)
			}
		})
	}
}
