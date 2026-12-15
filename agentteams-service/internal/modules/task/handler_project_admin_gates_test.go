package task

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestAuthorizeProjectAdminRoles pins the owner/admin role gate used by
// project settings and project-level lifecycle routes: owner/admin pass,
// write-level members fail, and non-members stay hidden as 404.
func TestAuthorizeProjectAdminRoles(t *testing.T) {
	cases := []struct {
		name       string
		actorType  string
		actorID    string
		team       string
		members    [][2]string
		teams      [][3]string
		wantErr    error
		wantHidden bool
	}{
		{name: "owner", actorType: "human", actorID: "alice", members: [][2]string{{"alice", "owner"}}},
		{name: "admin", actorType: "human", actorID: "bob", members: [][2]string{{"bob", "admin"}}},
		{name: "reviewer denied", actorType: "human", actorID: "alice", members: [][2]string{{"alice", "reviewer"}}, wantErr: ErrForbidden},
		{name: "contributor denied", actorType: "human", actorID: "alice", members: [][2]string{{"alice", "contributor"}}, wantErr: ErrForbidden},
		{name: "reader denied", actorType: "human", actorID: "alice", members: [][2]string{{"alice", "reader"}}, wantErr: ErrForbidden},
		{name: "team rw denied", actorType: "human", actorID: "alice", team: "team-1", teams: [][3]string{{"team-1", "rw"}}, wantErr: ErrForbidden},
		{name: "non-member hidden", actorType: "human", actorID: "outsider", wantErr: ErrACLHidden, wantHidden: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
			expectACLLoad(mock, "prj1", "team", tc.members, tc.teams)
			err = h.authorizeProjectAdmin(context.Background(), "prj1", Caller{ActorType: tc.actorType, ActorID: tc.actorID, TeamUID: tc.team})
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantHidden && !errors.Is(err, ErrACLHidden) {
				t.Fatalf("err = %v, want hidden ACL denial", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestProjectLifecycleRequiresOwnerAdmin pins the four project-level
// lifecycle routes against the generic project write gate: reviewer,
// contributor, reader and team-derived rw callers are forbidden, and a
// non-member sees the hidden 404 before any lifecycle store write.
func TestProjectLifecycleRequiresOwnerAdmin(t *testing.T) {
	actions := []string{"pause", "resume", "complete", "cancel", "replan"}
	roles := []struct {
		name    string
		role    string
		team    string
		teamRow bool
		want    int
	}{
		{name: "reviewer", role: "reviewer", want: http.StatusForbidden},
		{name: "contributor", role: "contributor", want: http.StatusForbidden},
		{name: "reader", role: "reader", want: http.StatusForbidden},
		{name: "team rw", team: "team-1", teamRow: true, want: http.StatusForbidden},
		{name: "outsider", want: http.StatusNotFound},
	}
	for _, action := range actions {
		for _, role := range roles {
			t.Run(action+"/"+role.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
				mux := http.NewServeMux()
				h.RegisterAt(mux, "/internal/v1")
				var members [][2]string
				if role.role != "" {
					members = [][2]string{{"alice", role.role}}
				}
				var teams [][3]string
				if role.teamRow {
					teams = [][3]string{{role.team, "rw"}}
				}
				expectACLLoad(mock, "prj1", "team", members, teams)
				req := httptest.NewRequest(http.MethodPost, "/internal/v1/projects/prj1/"+action, strings.NewReader(`{"source":"user"}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Atf-Actor-Type", "human")
				req.Header.Set("X-Atf-Actor", "alice")
				if role.team != "" {
					req.Header.Set("X-Atf-Team", role.team)
				}
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, req)
				if w.Code != role.want {
					t.Fatalf("status=%d want=%d body=%s", w.Code, role.want, w.Body.String())
				}
				if role.want == http.StatusNotFound && w.Header().Get("X-Atf-ACL-Hidden") != "1" {
					t.Fatalf("missing ACL-hidden marker: headers=%v", w.Header())
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// TestProjectLifecycleAllowsOwnerAdmin pins the positive side: owner and
// admin members reach the lifecycle store and complete a pause.
func TestProjectLifecycleAllowsOwnerAdmin(t *testing.T) {
	for _, tc := range []struct{ name, role string }{
		{name: "owner", role: "owner"},
		{name: "admin", role: "admin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			s := &Store{DB: db}
			s.Now = func() time.Time { return lifecycleNow }
			h := &Handler{Store: s, ACL: NewACLEvaluator(NewStore(db))}
			mux := http.NewServeMux()
			h.RegisterAt(mux, "/internal/v1")
			expectACLLoad(mock, "prj1", "team", [][2]string{{"alice", tc.role}}, nil)
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
				WillReturnRows(lifecycleProjectRow("active", "", 5))
			mock.ExpectExec("UPDATE projects SET status").
				WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectQuery("SELECT instance_id FROM workflow_instances WHERE project_uid").
				WillReturnRows(sqlmock.NewRows([]string{"instance_id"}).AddRow("pi1"))
			mock.ExpectExec("UPDATE workflow_instances SET status = 'paused', version = version \\+ 1, updated_at = \\? WHERE project_uid = \\? AND status = 'active'").
				WillReturnResult(sqlmock.NewResult(2, 1))
			mock.ExpectQuery("SELECT COALESCE\\(MAX\\(seq\\), 0\\) \\+ 1 FROM workflow_events").
				WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(3))
			mock.ExpectExec("INSERT INTO workflow_events").
				WithArgs(sqlmock.AnyArg(), "prj1", "pi1", 3, "project_paused", "human", "alice", sqlmock.AnyArg(), sqlmock.AnyArg()).
				WillReturnResult(sqlmock.NewResult(3, 1))
			mock.ExpectExec("INSERT INTO .*audit_events").
				WillReturnResult(sqlmock.NewResult(4, 1))
			mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).
				WillReturnResult(sqlmock.NewResult(5, 1))
			mock.ExpectCommit()
			req := httptest.NewRequest(http.MethodPost, "/internal/v1/projects/prj1/pause", strings.NewReader(`{"source":"user"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Atf-Actor-Type", "human")
			req.Header.Set("X-Atf-Actor", "alice")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"paused"`) {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestPutProjectMetaRequiresOwnerAdmin pins project settings commit to
// owner/admin instead of generic project write.
func TestPutProjectMetaRequiresOwnerAdmin(t *testing.T) {
	body := `{"project_uid":"prj1","status":"active","custom_key":"v1"}`
	for _, tc := range []struct {
		name   string
		role   string
		actor  string
		want   int
		hidden bool
	}{
		{name: "reviewer", role: "reviewer", actor: "alice", want: http.StatusForbidden},
		{name: "contributor", role: "contributor", actor: "alice", want: http.StatusForbidden},
		{name: "reader", role: "reader", actor: "alice", want: http.StatusForbidden},
		{name: "outsider", actor: "outsider", want: http.StatusNotFound, hidden: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
			mux := http.NewServeMux()
			h.RegisterAt(mux, "/internal/v1")
			var members [][2]string
			if tc.role != "" {
				members = [][2]string{{tc.actor, tc.role}}
			}
			expectACLLoad(mock, "prj1", "team", members, nil)
			req := httptest.NewRequest(http.MethodPut, "/internal/v1/projects/prj1/meta", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("If-Match", `"etag"`)
			req.Header.Set("X-Atf-Actor-Type", "human")
			req.Header.Set("X-Atf-Actor", tc.actor)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("status=%d want=%d body=%s", w.Code, tc.want, w.Body.String())
			}
			if tc.hidden && w.Header().Get("X-Atf-ACL-Hidden") != "1" {
				t.Fatalf("missing ACL-hidden marker: headers=%v", w.Header())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestPutProjectMetaAllowsOwnerAdmin pins the positive settings path for an
// owner and an admin, including the ETag CAS commit through the store.
func TestPutProjectMetaAllowsOwnerAdmin(t *testing.T) {
	for _, tc := range []struct{ name, role string }{
		{name: "owner", role: "owner"},
		{name: "admin", role: "admin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			s := &Store{DB: db}
			s.Now = func() time.Time { return lifecycleNow }
			h := &Handler{Store: s, ACL: NewACLEvaluator(NewStore(db))}
			mux := http.NewServeMux()
			h.RegisterAt(mux, "/internal/v1")
			expectACLLoad(mock, "prj1", "team", [][2]string{{"alice", tc.role}}, nil)
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT .* FROM projects WHERE project_uid").
				WillReturnRows(lifecycleProjectRow("active", "", 5))
			mock.ExpectExec(regexp.QuoteMeta("UPDATE projects SET name = ?, status = ?, owner_scope = ?, metadata_json = ?, version = version + 1, updated_at = ? WHERE project_uid = ? AND version = ?")).
				WithArgs("Proj", "active", "team", "{\"custom_key\":\"v1\"}", lifecycleNow, "prj1", int64(5)).
				WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectExec("INSERT INTO .*audit_events").
				WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_outbox")).
				WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectCommit()
			req := httptest.NewRequest(http.MethodPut, "/internal/v1/projects/prj1/meta", strings.NewReader(`{"project_uid":"prj1","status":"active","custom_key":"v1"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("If-Match", projectMetaETag("active", 5, nil))
			req.Header.Set("X-Atf-Actor-Type", "human")
			req.Header.Set("X-Atf-Actor", "alice")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if w.Header().Get("ETag") == "" {
				t.Fatal("missing ETag header")
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestProjectRoomMutationsRequireAdmin pins that room bind/unbind are admin
// mutations, not generic project writes: a reviewer is refused before any
// res.project_rooms change.
func TestProjectRoomMutationsRequireAdmin(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "bind", method: http.MethodPut, path: "/internal/v1/projects/prj1/rooms", body: `{"room_id":"!room-1:matrix.local"}`},
		{name: "unbind", method: http.MethodDelete, path: "/internal/v1/projects/prj1/rooms/%21room-1%3Amatrix.local"},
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
			expectProjectRow(mock, "prj1")
			expectACLLoad(mock, "prj1", "team", [][2]string{{"alice", "reviewer"}}, nil)
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Atf-Actor-Type", "human")
			req.Header.Set("X-Atf-Actor", "alice")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("status=%d want=403 body=%s", w.Code, w.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
