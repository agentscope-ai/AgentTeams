package task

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

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

func TestProjectOrgHumanGate(t *testing.T) {
	store := &Store{}
	cases := []struct {
		name      string
		actor     Actor
		wantErr   bool
		wantOwner string
	}{
		{name: "human", actor: Actor{Type: "human", ID: "alice"}, wantOwner: "alice"},
		{name: "L1 human admin", actor: Actor{Type: "system", ID: "root", Human: true}, wantOwner: "root"},
		{name: "raw system", actor: Actor{Type: "system", ID: "controller"}, wantErr: true},
		{name: "worker", actor: Actor{Type: "worker", ID: "w1"}, wantErr: true},
		{name: "team-leader", actor: Actor{Type: "team-leader", ID: "lead"}, wantErr: true},
		{name: "manager", actor: Actor{Type: "manager", ID: "m1"}, wantErr: true},
		{name: "external", actor: Actor{Type: "external", ID: "assistant"}, wantErr: true},
		{name: "human without id", actor: Actor{Type: "human"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner, err := store.ResolveProjectOrgOwner(context.Background(), tc.actor)
			if tc.wantErr {
				if !errors.Is(err, ErrForbidden) {
					t.Fatalf("err = %v, want ErrForbidden", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if owner != tc.wantOwner {
				t.Fatalf("owner = %q, want %q", owner, tc.wantOwner)
			}
		})
	}
}

func TestProjectOrgHandlerRejectsNonHuman(t *testing.T) {
	for _, actorType := range []string{"system", "worker", "team-leader", "manager", "external"} {
		t.Run(actorType, func(t *testing.T) {
			h := &Handler{Store: &Store{}}
			req := httptest.NewRequest(http.MethodGet, "/internal/v1/project-org", nil)
			req.Header.Set("X-Atf-Actor-Type", actorType)
			req.Header.Set("X-Atf-Actor", "caller")
			rec := httptest.NewRecorder()
			h.getProjectOrg(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403: %s", rec.Code, rec.Body.String())
			}
			if code := projectOrgErrorCode(t, rec.Body.Bytes()); code != "forbidden" {
				t.Fatalf("code = %q, want forbidden", code)
			}
		})
	}
}

func TestResolveProjectOrgOwnerCanonicalizesHumanAlias(t *testing.T) {
	res, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	store := &Store{Res: res}
	const q = "SELECT human_uid, username FROM humans WHERE human_uid = ? OR username = ? LIMIT 1"
	mock.ExpectQuery(regexp.QuoteMeta(q)).
		WithArgs("alice", "alice").
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}).AddRow("human-1", "alice"))
	owner, err := store.ResolveProjectOrgOwner(context.Background(), Actor{Type: "human", ID: "alice"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if owner != "human-1" {
		t.Fatalf("owner = %q, want human-1", owner)
	}
	mock.ExpectQuery(regexp.QuoteMeta(q)).
		WithArgs("bob", "bob").
		WillReturnError(sql.ErrNoRows)
	owner, err = store.ResolveProjectOrgOwner(context.Background(), Actor{Type: "human", ID: "bob"})
	if err != nil {
		t.Fatalf("resolve fallback: %v", err)
	}
	if owner != "bob" {
		t.Fatalf("owner fallback = %q, want bob", owner)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestProjectOrgUpdateValidation(t *testing.T) {
	tooManyGroups := make([]ProjectOrgGroup, 0, projectOrgMaxGroups+1)
	for i := 0; i <= projectOrgMaxGroups; i++ {
		tooManyGroups = append(tooManyGroups, ProjectOrgGroup{ID: "g" + itoa(i), Name: "group-" + itoa(i)})
	}
	tooManyRefs := map[string]string{}
	for i := 0; i < projectOrgMaxRefs; i++ {
		tooManyRefs["p"+padULID(i)] = ""
	}
	cases := []struct {
		name    string
		upd     ProjectOrgUpdate
		wantErr bool
	}{
		{
			name: "valid document",
			upd: ProjectOrgUpdate{
				Groups:      []ProjectOrgGroup{{ID: "g1", Name: "Work", Pinned: true}},
				Assignments: map[string]string{"p1": "g1", "p2": ""},
				Archived:    []string{"p2"},
				Sort:        projectOrgSortCustom,
				CustomOrder: []string{"p2", "p1"},
				GroupOrders: map[string][]string{"g1": {"p1"}, "__none__": {"p2"}},
			},
		},
		{name: "default sort", upd: ProjectOrgUpdate{}},
		{
			name: "duplicate group names case-insensitive",
			upd: ProjectOrgUpdate{Groups: []ProjectOrgGroup{
				{ID: "g1", Name: "Work"}, {ID: "g2", Name: " work "},
			}},
			wantErr: true,
		},
		{
			name: "duplicate group ids",
			upd: ProjectOrgUpdate{Groups: []ProjectOrgGroup{
				{ID: "g1", Name: "A"}, {ID: "g1", Name: "B"},
			}},
			wantErr: true,
		},
		{
			name:    "group name too long",
			upd:     ProjectOrgUpdate{Groups: []ProjectOrgGroup{{ID: "g1", Name: strings.Repeat("x", projectOrgMaxNameLen+1)}}},
			wantErr: true,
		},
		{
			name:    "group id too long",
			upd:     ProjectOrgUpdate{Groups: []ProjectOrgGroup{{ID: strings.Repeat("g", projectOrgMaxIDLen+1), Name: "A"}}},
			wantErr: true,
		},
		{
			name:    "empty group name",
			upd:     ProjectOrgUpdate{Groups: []ProjectOrgGroup{{ID: "g1", Name: "   "}}},
			wantErr: true,
		},
		{name: "invalid sort", upd: ProjectOrgUpdate{Sort: "size"}, wantErr: true},
		{
			name:    "pseudo bucket in assignments",
			upd:     ProjectOrgUpdate{Assignments: map[string]string{"__none__": ""}},
			wantErr: true,
		},
		{
			name:    "source pseudo bucket in custom order",
			upd:     ProjectOrgUpdate{CustomOrder: []string{"__src:cron"}},
			wantErr: true,
		},
		{
			name:    "blank assignment group id",
			upd:     ProjectOrgUpdate{Assignments: map[string]string{"p1": "   "}},
			wantErr: true,
		},
		{name: "too many groups", upd: ProjectOrgUpdate{Groups: tooManyGroups}, wantErr: true},
		{
			name:    "too many project references",
			upd:     ProjectOrgUpdate{Assignments: tooManyRefs, Archived: []string{"p-extra"}},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upd := tc.upd
			err := normalizeProjectOrgUpdate(&upd)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidRequest) {
					t.Fatalf("err = %v, want ErrInvalidRequest", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.name == "default sort" && upd.Sort != projectOrgSortRecent {
				t.Fatalf("default sort = %q, want recent", upd.Sort)
			}
		})
	}
}

func TestProjectOrgFilterVisibility(t *testing.T) {
	doc := &ProjectOrgView{
		Version:     3,
		ETag:        "org-3",
		Groups:      []ProjectOrgGroup{{ID: "g1", Name: "Work"}},
		Assignments: map[string]string{"p1": "g1", "p2": "", "p3": "g1"},
		Archived:    []string{"p2", "p1"},
		Sort:        projectOrgSortCustom,
		CustomOrder: []string{"p2", "p1", "p3"},
		GroupOrders: map[string][]string{
			"g1":         {"p1", "p2"},
			"__src:cron": {"p2"},
			"__none__":   {"p2"},
		},
	}
	filterProjectOrgView(doc, map[string]bool{"p1": true})
	if len(doc.Assignments) != 1 || doc.Assignments["p1"] != "g1" {
		t.Fatalf("assignments = %v, want only p1", doc.Assignments)
	}
	if len(doc.Archived) != 1 || doc.Archived[0] != "p1" {
		t.Fatalf("archived = %v, want [p1]", doc.Archived)
	}
	if len(doc.CustomOrder) != 1 || doc.CustomOrder[0] != "p1" {
		t.Fatalf("custom_order = %v, want [p1]", doc.CustomOrder)
	}
	if len(doc.GroupOrders) != 3 {
		t.Fatalf("group_orders keys = %v, want all bucket keys preserved", doc.GroupOrders)
	}
	if got := doc.GroupOrders["g1"]; len(got) != 1 || got[0] != "p1" {
		t.Fatalf("group_orders[g1] = %v, want [p1]", got)
	}
	for _, key := range []string{"__src:cron", "__none__"} {
		got, ok := doc.GroupOrders[key]
		if !ok {
			t.Fatalf("pseudo bucket %q dropped", key)
		}
		if got == nil || len(got) != 0 {
			t.Fatalf("group_orders[%s] = %#v, want empty non-nil list", key, got)
		}
	}
	if len(doc.Groups) != 1 {
		t.Fatalf("groups = %v, want unchanged", doc.Groups)
	}
}

func TestProjectOrgEmptyDocumentVersionZero(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := NewStore(db)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT version, sort_mode, custom_order_json, group_orders_json FROM project_org_state WHERE owner_type = ? AND owner_id = ?")).
		WithArgs("human", "h1").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT group_id, name, pinned, sort_order FROM project_org_groups WHERE owner_type = ? AND owner_id = ? ORDER BY sort_order, group_id")).
		WithArgs("human", "h1").
		WillReturnRows(sqlmock.NewRows([]string{"group_id", "name", "pinned", "sort_order"}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, group_override, group_id, archived FROM project_org_items WHERE owner_type = ? AND owner_id = ? ORDER BY project_uid")).
		WithArgs("human", "h1").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid", "group_override", "group_id", "archived"}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM projects")).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}))
	doc, err := store.GetProjectOrg(context.Background(), "h1", Caller{ActorType: "system", ActorID: "admin"})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if doc.Version != 0 || doc.ETag != "org-0" {
		t.Fatalf("version/etag = %d/%q, want 0/org-0", doc.Version, doc.ETag)
	}
	if doc.Groups == nil || len(doc.Groups) != 0 {
		t.Fatalf("groups = %#v, want empty non-nil", doc.Groups)
	}
	if doc.Assignments == nil || len(doc.Assignments) != 0 {
		t.Fatalf("assignments = %#v, want empty non-nil", doc.Assignments)
	}
	if doc.Archived == nil || len(doc.Archived) != 0 || doc.CustomOrder == nil || len(doc.CustomOrder) != 0 {
		t.Fatalf("archived/custom_order = %#v/%#v", doc.Archived, doc.CustomOrder)
	}
	if doc.Sort != projectOrgSortRecent || doc.GroupOrders == nil || len(doc.GroupOrders) != 0 {
		t.Fatalf("sort/group_orders = %q/%#v", doc.Sort, doc.GroupOrders)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestProjectOrgGetFiltersByVisibility(t *testing.T) {
	res, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := &Store{DB: db, Res: res}
	resMock.ExpectQuery(regexp.QuoteMeta("SELECT human_uid, username FROM humans WHERE human_uid = ? OR username = ? LIMIT 1")).
		WithArgs("alice", "alice").
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}).AddRow("human-1", "alice"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT version, sort_mode, custom_order_json, group_orders_json FROM project_org_state WHERE owner_type = ? AND owner_id = ?")).
		WithArgs("human", "human-1").
		WillReturnRows(sqlmock.NewRows([]string{"version", "sort_mode", "custom_order_json", "group_orders_json"}).
			AddRow(3, "custom", []byte(`["p1","p2"]`), []byte(`{"g1":["p1","p2"],"__src:cron":["p2"],"__none__":["p2"]}`)))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT group_id, name, pinned, sort_order FROM project_org_groups WHERE owner_type = ? AND owner_id = ? ORDER BY sort_order, group_id")).
		WithArgs("human", "human-1").
		WillReturnRows(sqlmock.NewRows([]string{"group_id", "name", "pinned", "sort_order"}).AddRow("g1", "Work", 1, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, group_override, group_id, archived FROM project_org_items WHERE owner_type = ? AND owner_id = ? ORDER BY project_uid")).
		WithArgs("human", "human-1").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid", "group_override", "group_id", "archived"}).
			AddRow("p1", 1, "g1", 0).
			AddRow("p2", 1, nil, 1))
	visibleSQL := "SELECT project_uid FROM projects WHERE EXISTS (SELECT 1 FROM project_members m WHERE m.project_uid = projects.project_uid AND m.principal_uid IN (?,?))"
	mock.ExpectQuery(regexp.QuoteMeta(visibleSQL)).
		WithArgs("alice", "human-1").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow("p1"))
	doc, err := store.GetProjectOrg(context.Background(), "human-1", Caller{ActorType: "human", ActorID: "alice"})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if doc.Version != 3 || doc.ETag != "org-3" {
		t.Fatalf("version/etag = %d/%q", doc.Version, doc.ETag)
	}
	if len(doc.Groups) != 1 || !doc.Groups[0].Pinned {
		t.Fatalf("groups = %#v", doc.Groups)
	}
	if len(doc.Assignments) != 1 || doc.Assignments["p1"] != "g1" {
		t.Fatalf("assignments = %v, want only p1", doc.Assignments)
	}
	if len(doc.Archived) != 0 {
		t.Fatalf("archived = %v, want empty", doc.Archived)
	}
	if len(doc.CustomOrder) != 1 || doc.CustomOrder[0] != "p1" {
		t.Fatalf("custom_order = %v, want [p1]", doc.CustomOrder)
	}
	for _, key := range []string{"g1", "__src:cron", "__none__"} {
		if _, ok := doc.GroupOrders[key]; !ok {
			t.Fatalf("bucket %q missing after filter", key)
		}
	}
	if got := doc.GroupOrders["g1"]; len(got) != 1 || got[0] != "p1" {
		t.Fatalf("group_orders[g1] = %v, want [p1]", got)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet res expectations: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestProjectOrgVisibleProjectsUnionMembersAndTeams(t *testing.T) {
	res, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := &Store{DB: db, Res: res}
	resMock.ExpectQuery(regexp.QuoteMeta("SELECT human_uid, username FROM humans WHERE human_uid = ? OR username = ? LIMIT 1")).
		WithArgs("alice", "alice").
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}).AddRow("human-1", "alice"))
	resMock.ExpectQuery(regexp.QuoteMeta("SELECT team_uid, team_slug FROM teams WHERE team_uid = ? OR team_slug = ? LIMIT 1")).
		WithArgs("team-a", "team-a").
		WillReturnRows(sqlmock.NewRows([]string{"team_uid", "team_slug"}).AddRow("team-uid-1", "team-a"))
	visibleSQL := "SELECT project_uid FROM projects WHERE EXISTS (SELECT 1 FROM project_members m WHERE m.project_uid = projects.project_uid AND m.principal_uid IN (?,?)) OR EXISTS (SELECT 1 FROM project_teams t WHERE t.project_uid = projects.project_uid AND t.team_uid IN (?,?))"
	mock.ExpectQuery(regexp.QuoteMeta(visibleSQL)).
		WithArgs("alice", "human-1", "team-a", "team-uid-1").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow("p1").AddRow("p2"))
	visible, err := store.VisibleProjectUIDsForCaller(context.Background(), Caller{
		ActorType: "human", ActorID: "alice", Teams: []string{"team-a"},
	})
	if err != nil {
		t.Fatalf("visible: %v", err)
	}
	if !visible["p1"] || !visible["p2"] || len(visible) != 2 {
		t.Fatalf("visible = %v, want p1 and p2", visible)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet res expectations: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestProjectOrgETagTolerance(t *testing.T) {
	for _, header := range []string{"org-7", `"org-7"`, `W/"org-7"`, " W/org-7 "} {
		if !projectOrgETagMatches(header, "org-7") {
			t.Fatalf("header %q should match org-7", header)
		}
	}
	if projectOrgETagMatches("org-6", "org-7") {
		t.Fatal("org-6 must not match org-7")
	}
}

func TestProjectOrgPutMissingIfMatch428(t *testing.T) {
	h := &Handler{Store: &Store{}}
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/project-org", strings.NewReader(`{"sort":"recent"}`))
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "alice")
	rec := httptest.NewRecorder()
	h.putProjectOrg(rec, req)
	if rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("status = %d, want 428: %s", rec.Code, rec.Body.String())
	}
	if code := projectOrgErrorCode(t, rec.Body.Bytes()); code != "precondition_required" {
		t.Fatalf("code = %q, want precondition_required", code)
	}
}

func TestProjectOrgPutStaleETag409(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db)}
	mock.ExpectBegin()
	mock.ExpectExec("INSERT IGNORE INTO project_org_state").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT version FROM project_org_state WHERE owner_type = ? AND owner_id = ? FOR UPDATE")).
		WithArgs("human", "alice").
		WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow(2))
	mock.ExpectRollback()
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/project-org", strings.NewReader(`{"groups":[],"assignments":{},"archived":[],"sort":"recent","custom_order":[],"group_orders":{}}`))
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "alice")
	req.Header.Set("If-Match", "org-1")
	rec := httptest.NewRecorder()
	h.putProjectOrg(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("ETag"); got != "org-2" {
		t.Fatalf("ETag = %q, want current org-2", got)
	}
	if code := projectOrgErrorCode(t, rec.Body.Bytes()); code != "conflict_version" {
		t.Fatalf("code = %q, want conflict_version", code)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestProjectOrgPutExplicitUngroupedAndFullReplace(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db)}
	mock.ExpectBegin()
	mock.ExpectExec("INSERT IGNORE INTO project_org_state").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT version FROM project_org_state WHERE owner_type = ? AND owner_id = ? FOR UPDATE")).
		WithArgs("human", "alice").
		WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow(2))
	visibleSQL := "SELECT project_uid FROM projects WHERE EXISTS (SELECT 1 FROM project_members m WHERE m.project_uid = projects.project_uid AND m.principal_uid IN (?))"
	mock.ExpectQuery(regexp.QuoteMeta(visibleSQL)).
		WithArgs("alice").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow("p1").AddRow("p2"))
	mock.ExpectExec("UPDATE project_org_state SET version").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DELETE FROM project_org_groups").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("INSERT INTO project_org_groups").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DELETE FROM project_org_items").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("INSERT INTO project_org_items").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO project_org_items").
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	body := `{
		"groups":[{"id":"g1","name":"Work","pinned":true,"sort_order":0}],
		"assignments":{"p1":"g1","p2":""},
		"archived":["p2"],
		"sort":"custom",
		"custom_order":["p2","p1"],
		"group_orders":{"g1":["p1"],"__src:cron":[],"__none__":["p2"]}
	}`
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/project-org", strings.NewReader(body))
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "alice")
	req.Header.Set("If-Match", `W/"org-2"`)
	rec := httptest.NewRecorder()
	h.putProjectOrg(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("ETag"); got != "org-3" {
		t.Fatalf("ETag = %q, want org-3", got)
	}
	var doc ProjectOrgView
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if doc.Version != 3 || doc.ETag != "org-3" {
		t.Fatalf("version/etag = %d/%q", doc.Version, doc.ETag)
	}
	if v, ok := doc.Assignments["p2"]; !ok || v != "" {
		t.Fatalf("explicit ungrouped p2 lost: %v", doc.Assignments)
	}
	if doc.Assignments["p1"] != "g1" {
		t.Fatalf("p1 assignment = %q", doc.Assignments["p1"])
	}
	if len(doc.Archived) != 1 || doc.Archived[0] != "p2" {
		t.Fatalf("archived = %v, want [p2]", doc.Archived)
	}
	if len(doc.CustomOrder) != 2 || doc.CustomOrder[0] != "p2" || doc.CustomOrder[1] != "p1" {
		t.Fatalf("custom_order = %v, want [p2 p1]", doc.CustomOrder)
	}
	if len(doc.Groups) != 1 || !doc.Groups[0].Pinned || doc.Groups[0].Name != "Work" {
		t.Fatalf("groups = %#v", doc.Groups)
	}
	if _, ok := doc.GroupOrders["__src:cron"]; !ok {
		t.Fatalf("pseudo bucket dropped: %v", doc.GroupOrders)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestProjectOrgPutHiddenReference404(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db)}
	mock.ExpectBegin()
	mock.ExpectExec("INSERT IGNORE INTO project_org_state").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT version FROM project_org_state WHERE owner_type = ? AND owner_id = ? FOR UPDATE")).
		WithArgs("human", "alice").
		WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow(0))
	visibleSQL := "SELECT project_uid FROM projects WHERE EXISTS (SELECT 1 FROM project_members m WHERE m.project_uid = projects.project_uid AND m.principal_uid IN (?))"
	mock.ExpectQuery(regexp.QuoteMeta(visibleSQL)).
		WithArgs("alice").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}).AddRow("p1"))
	mock.ExpectRollback()
	body := `{"groups":[],"assignments":{"p2":""},"archived":[],"sort":"recent","custom_order":[],"group_orders":{}}`
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/project-org", strings.NewReader(body))
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "alice")
	req.Header.Set("If-Match", "org-0")
	rec := httptest.NewRecorder()
	h.putProjectOrg(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Atf-ACL-Hidden") != "1" {
		t.Fatalf("ACL-hidden marker missing: %v", rec.Header())
	}
	if code := projectOrgErrorCode(t, rec.Body.Bytes()); code != "not_found" {
		t.Fatalf("code = %q, want not_found", code)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestProjectOrgPutRejectsUnknownBodyFields(t *testing.T) {
	h := &Handler{Store: &Store{}}
	req := httptest.NewRequest(http.MethodPut, "/internal/v1/project-org", strings.NewReader(`{"version":1,"sort":"recent"}`))
	req.Header.Set("X-Atf-Actor-Type", "human")
	req.Header.Set("X-Atf-Actor", "alice")
	req.Header.Set("If-Match", "org-0")
	rec := httptest.NewRecorder()
	h.putProjectOrg(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if code := projectOrgErrorCode(t, rec.Body.Bytes()); code != "invalid_request" {
		t.Fatalf("code = %q, want invalid_request", code)
	}
}

func projectOrgErrorCode(t *testing.T, body []byte) string {
	t.Helper()
	var out struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode error body %q: %v", string(body), err)
	}
	return out.Error.Code
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func padULID(n int) string {
	s := itoa(n)
	return strings.Repeat("0", 4-len(s)) + s
}
