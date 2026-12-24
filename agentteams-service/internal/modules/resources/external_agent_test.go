package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

func TestNormalizeExternalAgentRole(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"worker", "worker", true},
		{"secretary", "secretary", true},
		{"assistant", "secretary", true}, // legacy CR/public-API alias
		{" Secretary ", "secretary", true},
		{"", "", false},
		{"consultant", "", false},
		{"observer", "", false},
		{"admin", "", false},
	}
	for _, tc := range cases {
		got, err := normalizeExternalAgentRole(tc.in)
		if (err == nil) != tc.ok {
			t.Errorf("normalizeExternalAgentRole(%q) error = %v, want ok=%v", tc.in, err, tc.ok)
			continue
		}
		if tc.ok && got != tc.want {
			t.Errorf("normalizeExternalAgentRole(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestValidateExternalAgentOwnership(t *testing.T) {
	if err := validateExternalAgentOwnership(ExternalAgentRoleWorker, "mobiledev", ""); err != nil {
		t.Fatalf("worker with team should pass: %v", err)
	}
	if err := validateExternalAgentOwnership(ExternalAgentRoleWorker, "", ""); err == nil {
		t.Fatal("worker without team must fail")
	}
	if err := validateExternalAgentOwnership(ExternalAgentRoleSecretary, "", "alice"); err != nil {
		t.Fatalf("secretary with owner should pass: %v", err)
	}
	if err := validateExternalAgentOwnership(ExternalAgentRoleSecretary, "team-a", ""); err == nil {
		t.Fatal("secretary without ownerHuman must fail")
	}
	if err := validateExternalAgentOwnership("consultant", "team-a", "alice"); err == nil {
		t.Fatal("reserved role must fail")
	}
}

func TestRecordFromDocumentRoleAndBinding(t *testing.T) {
	doc := `{
		"metadata":{"name":"e2e-secretary-qp003","resourceVersion":"7","creationTimestamp":"2026-12-17T09:00:00Z"},
		"spec":{"name":"e2e-secretary-qp003","type":"external","runtime":"qwenpaw","role":"assistant","ownerHuman":"l2-tester","matrixHandle":"e2e-secretary-qp003","displayName":"QP003","delegatedTeams":["deepteam"]},
		"status":{"status":"bound","matrixUserId":"@qp003:matrix","bindingTokenHash":"` + strings.Repeat("a", 64) + `","boundAt":"2026-12-17T09:00:01Z","bindingExpiresAt":"2027-01-16T09:00:01Z","roomIds":["!r1:matrix","!r2:matrix"]}
	}`
	rec, err := RecordFromDocument([]byte(doc), "e2e-secretary-qp003")
	if err != nil {
		t.Fatalf("RecordFromDocument: %v", err)
	}
	if rec.Role != ExternalAgentRoleSecretary {
		t.Fatalf("role = %q, want canonical secretary", rec.Role)
	}
	if rec.TeamKey != "" || rec.OwnerHuman != "l2-tester" || len(rec.DelegatedTeams) != 1 {
		t.Fatalf("ownership not preserved: team=%q owner=%q delegated=%v", rec.TeamKey, rec.OwnerHuman, rec.DelegatedTeams)
	}
	if rec.BindingTokenHash == "" || rec.Status != "bound" || len(rec.Rooms) != 2 || rec.Binding.BindingExpiresAt == "" || rec.BoundUntil == nil {
		t.Fatalf("binding not preserved: %+v", rec)
	}
	if rec.Version != 7 || rec.CreatedAt.IsZero() {
		t.Fatalf("metadata mapping: version=%d created=%v", rec.Version, rec.CreatedAt)
	}

	// Re-rendering the document keeps the canonical role and every binding
	// field (the service is the persistence authority).
	raw, err := rec.Document()
	if err != nil {
		t.Fatalf("Document: %v", err)
	}
	if !strings.Contains(string(raw), `"role":"secretary"`) || !strings.Contains(string(raw), `"bindingTokenHash":"`+strings.Repeat("a", 64)+`"`) {
		t.Fatalf("document lost role/binding: %s", raw)
	}

	// Empty role has no default; reserved roles are rejected.
	for _, bad := range []string{
		`{"metadata":{"name":"x"},"spec":{"role":""},"status":{}}`,
		`{"metadata":{"name":"x"},"spec":{"role":"consultant"},"status":{}}`,
		`{"metadata":{"name":"x"},"spec":{"role":"observer"},"status":{}}`,
		`{"metadata":{"name":"x"},"spec":{},"status":{}}`,
	} {
		if _, err := RecordFromDocument([]byte(bad), ""); err == nil {
			t.Errorf("RecordFromDocument(%s) unexpectedly succeeded", bad)
		}
	}
}

func TestExternalAgentCreateValidationBeforeDB(t *testing.T) {
	store, mock := newMockStore(t)
	ctx := context.Background()
	bad := []*ExternalAgentRecord{
		{Name: "a", Role: ""},                                            // no default
		{Name: "b", Role: "consultant"},                                  // reserved
		{Name: "c", Role: "observer"},                                    // reserved
		{Name: "d", Role: ExternalAgentRoleWorker},                       // worker needs a team
		{Name: "e", Role: ExternalAgentRoleSecretary},                    // secretary needs an owner
		{Name: "f", Role: ExternalAgentRoleSecretary, OwnerHuman: ""},    // same
		{Name: "g", Role: ExternalAgentRoleWorker, TeamKey: "  "},        // blank team
		{Name: "h", Role: ExternalAgentRoleSecretary, OwnerHuman: " x "}, // ok? validated below
	}
	for _, rec := range bad[:7] {
		_, err := store.CreateExternalAgent(ctx, rec)
		if err == nil || !errors.Is(err, ErrExternalAgentInvalid) {
			t.Errorf("CreateExternalAgent(%s role=%q) error = %v, want ErrExternalAgentInvalid", rec.Name, rec.Role, err)
		}
	}
	// No SQL should have run for any rejected record (validation precedes
	// team resolution / insert).
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected SQL during validation: %v", err)
	}

	// Secretary with owner passes validation; Update rejects the same invalid
	// shapes before touching the row.
	store2, mock2 := newMockStore(t)
	if _, err := store2.UpdateExternalAgent(ctx, &ExternalAgentRecord{Name: "a", Role: "consultant", Version: 1}); err == nil || !errors.Is(err, ErrExternalAgentInvalid) {
		t.Fatalf("UpdateExternalAgent reserved role error = %v, want ErrExternalAgentInvalid", err)
	}
	if _, err := store2.UpdateExternalAgent(ctx, &ExternalAgentRecord{Name: "a", Role: ExternalAgentRoleWorker, Version: 1}); err == nil || !errors.Is(err, ErrExternalAgentInvalid) {
		t.Fatalf("UpdateExternalAgent worker without team error = %v, want ErrExternalAgentInvalid", err)
	}
	if err := mock2.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected SQL during update validation: %v", err)
	}
}

func externalAgentRow(name, role, teamKey, owner string, delegated []string) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{
		"agent_uid", "name", "team_uid", "team_key", "runtime", "role", "display_name", "status",
		"bound_until", "matrix_user_id", "binding_token_hash", "owner_human", "delegated_teams_json",
		"join_codes_json", "binding_json", "rooms_json", "metadata_json", "version", "created_at",
		"updated_at", "deleted_at",
	})
	delegatedJSON, _ := json.Marshal(delegated)
	return rows.AddRow("uid-"+name, name, "", teamKey, "qwen-code", role, "", "bound", nil, "", "", owner, delegatedJSON,
		[]byte("[]"), []byte("{}"), []byte("[]"), []byte(`{"type":"external"}`), int64(3), storeTestNow, storeTestNow, nil)
}

// teamRows builds the GetTeam/ListTeams result (team_uid, slug, display, status, json).
func teamRows(specs ...string) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"team_uid", "team_slug", "display_name", "status", "team_json"})
	for i, spec := range specs {
		rows.AddRow(fmt.Sprintf("team-uid-%d", i), fmt.Sprintf("team-%c", 'a'+i), "Team", "Active", []byte(spec))
	}
	return rows
}

func TestExternalAgentTeamScopeWorker(t *testing.T) {
	teamJSON := `{"metadata":{"name":"team-a"},"spec":{"admin":{"name":"alice"},"externalAgentMembers":[{"name":"ea1","role":"worker"}]}}`
	store, mock := newMockStore(t)
	mock.ExpectQuery(`SELECT .* FROM external_agents WHERE name = \? AND deleted_at IS NULL`).
		WithArgs("ea1").WillReturnRows(externalAgentRow("ea1", "worker", "team-a", "", nil))
	mock.ExpectQuery(`SELECT .* FROM teams t LEFT JOIN team_projections`).
		WithArgs("team-a").WillReturnRows(teamRows(teamJSON))
	teams, err := store.ExternalAgentTeamScope(context.Background(), "ea1")
	if err != nil {
		t.Fatalf("scope: %v", err)
	}
	if len(teams) != 1 || teams[0] != "team-a" {
		t.Fatalf("scope = %v, want [team-a]", teams)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestExternalAgentTeamScopeWorkerFailsClosed(t *testing.T) {
	cases := []struct {
		name     string
		teamJSON string
	}{
		{"not-in-roster", `{"metadata":{"name":"team-a"},"spec":{"admin":{"name":"alice"},"externalAgentMembers":[]}}`},
		{"no-human-anchor", `{"metadata":{"name":"team-a"},"spec":{"externalAgentMembers":[{"name":"ea1","role":"worker"}]}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, mock := newMockStore(t)
			mock.ExpectQuery(`SELECT .* FROM external_agents WHERE name = \? AND deleted_at IS NULL`).
				WithArgs("ea1").WillReturnRows(externalAgentRow("ea1", "worker", "team-a", "", nil))
			mock.ExpectQuery(`SELECT .* FROM teams t LEFT JOIN team_projections`).
				WithArgs("team-a").WillReturnRows(teamRows(tc.teamJSON))
			if _, err := store.ExternalAgentTeamScope(context.Background(), "ea1"); err == nil {
				t.Fatalf("%s: scope unexpectedly succeeded", tc.name)
			}
		})
	}
}

func TestExternalAgentTeamScopeSecretary(t *testing.T) {
	// Owner alice is L2: team-a via admin membership, team-b via
	// accessibleTeams, team-c is unrelated. delegatedTeams narrows to team-b.
	humanJSON := `{"metadata":{"name":"alice"},"spec":{"permissionLevel":2,"accessibleTeams":["team-b"]},"status":{"matrixUserID":"@alice:matrix"}}`
	teams := []string{
		`{"metadata":{"name":"team-a"},"spec":{"admin":{"name":"alice"}}}`,
		`{"metadata":{"name":"team-b"},"spec":{"humanMembers":[{"name":"alice","matrixUserId":"@alice:matrix"}]}}`,
		`{"metadata":{"name":"team-c"},"spec":{"admin":{"name":"bob"}}}`,
	}
	store, mock := newMockStore(t)
	mock.ExpectQuery(`SELECT .* FROM external_agents WHERE name = \? AND deleted_at IS NULL`).
		WithArgs("ea1").WillReturnRows(externalAgentRow("ea1", "secretary", "", "alice", []string{"team-b"}))
	mock.ExpectQuery(`SELECT .* FROM humans h LEFT JOIN human_deletions`).
		WithArgs("alice").WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username", "human_json"}).
		AddRow("human-uid", "alice", []byte(humanJSON)))
	mock.ExpectQuery(`SELECT .* FROM teams t LEFT JOIN team_projections`).
		WillReturnRows(teamRows(teams...))
	got, err := store.ExternalAgentTeamScope(context.Background(), "ea1")
	if err != nil {
		t.Fatalf("scope: %v", err)
	}
	if len(got) != 1 || got[0] != "team-b" {
		t.Fatalf("scope = %v, want [team-b]", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestExternalAgentTeamScopeSecretaryFailsClosed(t *testing.T) {
	// Missing owner human.
	store, mock := newMockStore(t)
	mock.ExpectQuery(`SELECT .* FROM external_agents WHERE name = \? AND deleted_at IS NULL`).
		WithArgs("ea1").WillReturnRows(externalAgentRow("ea1", "secretary", "", "alice", nil))
	mock.ExpectQuery(`SELECT .* FROM humans h LEFT JOIN human_deletions`).
		WithArgs("alice").WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username", "human_json"}))
	if _, err := store.ExternalAgentTeamScope(context.Background(), "ea1"); err == nil {
		t.Fatal("missing owner must fail closed")
	}

	// Owner with an unsupported permission level (L3).
	store2, mock2 := newMockStore(t)
	humanJSON := `{"metadata":{"name":"alice"},"spec":{"permissionLevel":3}}`
	mock2.ExpectQuery(`SELECT .* FROM external_agents WHERE name = \? AND deleted_at IS NULL`).
		WithArgs("ea1").WillReturnRows(externalAgentRow("ea1", "secretary", "", "alice", nil))
	mock2.ExpectQuery(`SELECT .* FROM humans h LEFT JOIN human_deletions`).
		WithArgs("alice").WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username", "human_json"}).
		AddRow("human-uid", "alice", []byte(humanJSON)))
	mock2.ExpectQuery(`SELECT .* FROM teams t LEFT JOIN team_projections`).WillReturnRows(teamRows())
	if _, err := store2.ExternalAgentTeamScope(context.Background(), "ea1"); err == nil {
		t.Fatal("L3 owner must fail closed")
	}
}

func TestExternalAgentFieldDiffsRoleVocabulary(t *testing.T) {
	rec := &ExternalAgentRecord{
		Name: "ea1", Role: ExternalAgentRoleSecretary, OwnerHuman: "alice",
		DelegatedTeams: []string{"team-beta", "team-alpha"}, Status: "bound",
		BindingTokenHash: "h1", Binding: ExternalAgentBinding{BindingExpiresAt: "2027-01-18T00:00:00Z"},
		Metadata:  ExternalAgentMetadata{Type: "external", MatrixHandle: "ea1"},
		JoinCodes: []ExternalAgentJoinCode{{CodeID: "c1", CodeHash: "ch1", State: "CONSUMED", TTLHours: 168, CreatedAt: "t", ExpiresAt: "e"}},
	}
	var base verifyExternalAgentDocument
	raw := `{"metadata":{"name":"ea1"},"spec":{"role":"assistant","type":"external","ownerHuman":"alice","matrixHandle":"ea1","delegatedTeams":["team-alpha","team-beta"],"joinCodes":[{"codeId":"c1","codeHash":"ch1","state":"CONSUMED","ttlHours":168,"createdAt":"t","expiresAt":"e"}]},"status":{"status":"bound","bindingTokenHash":"h1","bindingExpiresAt":"2027-01-18T00:00:00Z"}}`
	if err := json.Unmarshal([]byte(raw), &base); err != nil {
		t.Fatalf("unmarshal base doc: %v", err)
	}
	if diffs := externalAgentFieldDiffs(&base, rec); len(diffs) != 0 {
		t.Fatalf("assistant/secretary vocabulary produced diffs: %v", diffs)
	}
	// Different binding hash / status / role / team are findings.
	bad := base
	bad.Status.Status = "unbound"
	bad.Status.BindingTokenHash = "other"
	bad.Spec.Role = "worker"
	bad.Spec.Team = "team-a"
	diffs := externalAgentFieldDiffs(&bad, rec)
	joined := strings.Join(diffs, ",")
	for _, want := range []string{"spec.role", "status.status", "status.bindingTokenHash", "spec.team"} {
		if !strings.Contains(joined, want) {
			t.Errorf("diff %q missing from %v", want, diffs)
		}
	}
}

// --- handler tests over an in-memory store -----------------------------------

type fakeEAStore struct {
	mu        sync.Mutex
	agents    map[string]*ExternalAgentRecord
	scopes    map[string][]string
	scopeErr  map[string]error
	roster    []string
	rosterErr map[string]error
}

func newFakeEAStore() *fakeEAStore {
	return &fakeEAStore{
		agents:    map[string]*ExternalAgentRecord{},
		scopes:    map[string][]string{},
		scopeErr:  map[string]error{},
		rosterErr: map[string]error{},
	}
}

func cloneEARec(rec *ExternalAgentRecord) *ExternalAgentRecord {
	if rec == nil {
		return nil
	}
	out := *rec
	out.JoinCodes = append([]ExternalAgentJoinCode(nil), rec.JoinCodes...)
	out.Rooms = append([]string(nil), rec.Rooms...)
	out.DelegatedTeams = append([]string(nil), rec.DelegatedTeams...)
	return &out
}

func (f *fakeEAStore) ListExternalAgents(context.Context) ([]*ExternalAgentRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	names := make([]string, 0, len(f.agents))
	for name := range f.agents {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]*ExternalAgentRecord, 0, len(names))
	for _, name := range names {
		out = append(out, cloneEARec(f.agents[name]))
	}
	return out, nil
}

func (f *fakeEAStore) GetExternalAgent(_ context.Context, name string) (*ExternalAgentRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.agents[name]
	if !ok {
		return nil, ErrExternalAgentNotFound
	}
	return cloneEARec(rec), nil
}

func (f *fakeEAStore) FindExternalAgentByBindingToken(_ context.Context, hash string) (*ExternalAgentRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, rec := range f.agents {
		if rec.BindingTokenHash == hash {
			return cloneEARec(rec), nil
		}
	}
	return nil, ErrExternalAgentNotFound
}

func (f *fakeEAStore) CreateExternalAgent(_ context.Context, rec *ExternalAgentRecord) (*ExternalAgentRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.agents[rec.Name]; ok {
		return nil, ErrExternalAgentAlreadyExists
	}
	role, err := normalizeExternalAgentRole(rec.Role)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExternalAgentInvalid, err)
	}
	rec.Role = role
	if err := validateExternalAgentOwnership(rec.Role, rec.TeamKey, rec.OwnerHuman); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExternalAgentInvalid, err)
	}
	rec.AgentUID = "uid-" + rec.Name
	rec.Version = 1
	if rec.Status == "" {
		rec.Status = ExternalAgentStatusUnbound
	}
	f.agents[rec.Name] = cloneEARec(rec)
	return cloneEARec(rec), nil
}

func (f *fakeEAStore) UpdateExternalAgent(_ context.Context, rec *ExternalAgentRecord) (*ExternalAgentRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.agents[rec.Name]
	if !ok {
		return nil, ErrExternalAgentNotFound
	}
	if rec.Version != cur.Version {
		return nil, ErrExternalAgentConflict
	}
	role, err := normalizeExternalAgentRole(rec.Role)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExternalAgentInvalid, err)
	}
	rec.Role = role
	if err := validateExternalAgentOwnership(rec.Role, rec.TeamKey, rec.OwnerHuman); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrExternalAgentInvalid, err)
	}
	rec.Version++
	rec.AgentUID = cur.AgentUID
	f.agents[rec.Name] = cloneEARec(rec)
	return cloneEARec(rec), nil
}

func (f *fakeEAStore) DeleteExternalAgent(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.agents[name]; !ok {
		return ErrExternalAgentNotFound
	}
	delete(f.agents, name)
	return nil
}

func (f *fakeEAStore) ExternalAgentTeamScope(_ context.Context, name string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.scopeErr[name]; err != nil {
		return nil, err
	}
	if teams, ok := f.scopes[name]; ok {
		return append([]string(nil), teams...), nil
	}
	return nil, fmt.Errorf("scope unavailable for %q", name)
}

func (f *fakeEAStore) AddExternalAgentToTeamRoster(_ context.Context, teamName, agentName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.rosterErr[teamName]; err != nil {
		return err
	}
	f.roster = append(f.roster, teamName+"/"+agentName)
	return nil
}

func (f *fakeEAStore) RemoveExternalAgentFromTeamRoster(_ context.Context, teamName, agentName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roster = append(f.roster, "-"+teamName+"/"+agentName)
	return nil
}

func newFakeEAHandler(t *testing.T) (*fakeEAStore, *httptest.Server) {
	t.Helper()
	store := newFakeEAStore()
	handler := &ExternalAgentHandler{Store: store}
	mux := http.NewServeMux()
	handler.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return store, srv
}

func eaRequest(t *testing.T, method, url, body string) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 && strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
		_ = json.Unmarshal(raw, &out)
	}
	return resp.StatusCode, out
}

func TestExternalAgentHandlerRoleValidation(t *testing.T) {
	store, srv := newFakeEAHandler(t)

	// worker: explicit role + team.
	code, doc := eaRequest(t, http.MethodPost, srv.URL+"/internal/v1/external-agents",
		`{"metadata":{"name":"android-dev"},"spec":{"name":"android-dev","role":"worker","team":"mobiledev","runtime":"qwen-code"},"status":{"status":"unbound"}}`)
	if code != http.StatusCreated {
		t.Fatalf("worker create = %d %v", code, doc)
	}
	if role := doc["spec"].(map[string]any)["role"]; role != "worker" {
		t.Fatalf("worker role = %v", role)
	}

	// secretary canonical value.
	code, doc = eaRequest(t, http.MethodPost, srv.URL+"/internal/v1/external-agents",
		`{"metadata":{"name":"sec-1"},"spec":{"name":"sec-1","role":"secretary","ownerHuman":"alice","delegatedTeams":["deepteam"]},"status":{"status":"unbound"}}`)
	if code != http.StatusCreated {
		t.Fatalf("secretary create = %d %v", code, doc)
	}
	if role := doc["spec"].(map[string]any)["role"]; role != "secretary" {
		t.Fatalf("secretary role = %v", role)
	}
	// Legacy CR alias is normalized to the canonical role.
	code, doc = eaRequest(t, http.MethodPost, srv.URL+"/internal/v1/external-agents",
		`{"metadata":{"name":"sec-2"},"spec":{"name":"sec-2","role":"assistant","ownerHuman":"alice","delegatedTeams":["deepteam"]},"status":{"status":"unbound"}}`)
	if code != http.StatusCreated {
		t.Fatalf("legacy assistant create = %d %v", code, doc)
	}
	if role := doc["spec"].(map[string]any)["role"]; role != "secretary" {
		t.Fatalf("legacy assistant role = %v, want canonical secretary", role)
	}

	// Invalid roles / missing role-specific ownership are 400 (not 500).
	for name, body := range map[string]string{
		"missing-role":       `{"metadata":{"name":"bad-1"},"spec":{"team":"mobiledev"},"status":{}}`,
		"reserved-role":      `{"metadata":{"name":"bad-2"},"spec":{"role":"consultant","ownerHuman":"alice"},"status":{}}`,
		"worker-no-team":     `{"metadata":{"name":"bad-3"},"spec":{"role":"worker"},"status":{}}`,
		"secretary-no-owner": `{"metadata":{"name":"bad-4"},"spec":{"role":"secretary","team":"deepteam"},"status":{}}`,
	} {
		code, doc := eaRequest(t, http.MethodPost, srv.URL+"/internal/v1/external-agents", body)
		if code != http.StatusBadRequest {
			t.Errorf("%s: status = %d %v, want 400", name, code, doc)
		}
	}

	// Update rejects the reserved role too.
	code, _ = eaRequest(t, http.MethodPut, srv.URL+"/internal/v1/external-agents/android-dev",
		`{"metadata":{"name":"android-dev","resourceVersion":"1"},"spec":{"role":"observer","team":"mobiledev"},"status":{}}`)
	if code != http.StatusBadRequest {
		t.Fatalf("update reserved role = %d, want 400", code)
	}
	if len(store.agents) != 3 {
		t.Fatalf("store agents = %d, want 3", len(store.agents))
	}
}

func TestExternalAgentHandlerCRUDRoundTrip(t *testing.T) {
	store, srv := newFakeEAHandler(t)
	store.scopes["android-dev"] = []string{"mobiledev"}

	code, doc := eaRequest(t, http.MethodPost, srv.URL+"/internal/v1/external-agents",
		`{"metadata":{"name":"android-dev"},"spec":{"name":"android-dev","role":"worker","team":"mobiledev","runtime":"qwen-code","displayName":"Android Dev"},"status":{"status":"unbound"}}`)
	if code != http.StatusCreated {
		t.Fatalf("create = %d %v", code, doc)
	}
	meta := doc["metadata"].(map[string]any)
	version := meta["resourceVersion"].(string)

	// bind: carry the binding token hash + expiry + rooms.
	update := fmt.Sprintf(`{"metadata":{"name":"android-dev","resourceVersion":%q},"spec":{"name":"android-dev","role":"worker","team":"mobiledev","runtime":"qwen-code","displayName":"Android Dev"},"status":{"status":"bound","matrixUserId":"@android-dev:matrix","bindingTokenHash":"%s","boundAt":"2026-12-19T00:25:26Z","bindingExpiresAt":"2027-01-18T00:25:26Z","roomIds":["!r1:matrix"]}}`, version, strings.Repeat("c", 64))
	code, doc = eaRequest(t, http.MethodPut, srv.URL+"/internal/v1/external-agents/android-dev", update)
	if code != http.StatusOK {
		t.Fatalf("bind update = %d %v", code, doc)
	}
	if got := doc["status"].(map[string]any)["bindingTokenHash"]; got != strings.Repeat("c", 64) {
		t.Fatalf("binding token hash not preserved: %v", got)
	}
	stored := store.agents["android-dev"]
	if stored.Status != "bound" || len(stored.Rooms) != 1 || stored.BindingTokenHash == "" {
		t.Fatalf("stored binding = %+v", stored)
	}

	// stale version is a 409.
	code, _ = eaRequest(t, http.MethodPut, srv.URL+"/internal/v1/external-agents/android-dev", update)
	if code != http.StatusConflict {
		t.Fatalf("stale update = %d, want 409", code)
	}

	// list / get / binding-token lookup / scope.
	code, list := eaRequest(t, http.MethodGet, srv.URL+"/internal/v1/external-agents", "")
	if code != http.StatusOK || list["count"].(float64) != 1 {
		t.Fatalf("list = %d %v", code, list)
	}
	code, doc = eaRequest(t, http.MethodGet, srv.URL+"/internal/v1/external-agents/android-dev", "")
	if code != http.StatusOK || doc["metadata"].(map[string]any)["name"] != "android-dev" {
		t.Fatalf("get = %d %v", code, doc)
	}
	code, doc = eaRequest(t, http.MethodGet, srv.URL+"/internal/v1/external-agent-bindings/"+strings.Repeat("c", 64), "")
	if code != http.StatusOK || doc["metadata"].(map[string]any)["name"] != "android-dev" {
		t.Fatalf("binding-token lookup = %d %v", code, doc)
	}
	code, scope := eaRequest(t, http.MethodGet, srv.URL+"/internal/v1/external-agents/android-dev/scope", "")
	if code != http.StatusOK {
		t.Fatalf("scope = %d %v", code, scope)
	}
	if teams := scope["teams"].([]any); len(teams) != 1 || teams[0] != "mobiledev" {
		t.Fatalf("scope teams = %v", scope["teams"])
	}
	if scope["ownerHuman"] != "" {
		t.Fatalf("worker scope ownerHuman = %v, want empty", scope["ownerHuman"])
	}

	// roster add + delete.
	code, _ = eaRequest(t, http.MethodPost, srv.URL+"/internal/v1/teams/mobiledev/external-agents", `{"agent":"android-dev"}`)
	if code != http.StatusOK || len(store.roster) != 1 || store.roster[0] != "mobiledev/android-dev" {
		t.Fatalf("roster add = %d %v", code, store.roster)
	}
	code, _ = eaRequest(t, http.MethodDelete, srv.URL+"/internal/v1/external-agents/android-dev", "")
	if code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", code)
	}
	code, _ = eaRequest(t, http.MethodGet, srv.URL+"/internal/v1/external-agents/android-dev", "")
	if code != http.StatusNotFound {
		t.Fatalf("get after delete = %d, want 404", code)
	}
}

func TestExternalAgentHandlerScopeFailsClosed(t *testing.T) {
	store, srv := newFakeEAHandler(t)
	store.agents["sec-1"] = &ExternalAgentRecord{Name: "sec-1", Role: "secretary", OwnerHuman: "alice", Version: 1}
	store.scopeErr["sec-1"] = errors.New("external agent owner human \"alice\" not found")
	code, body := eaRequest(t, http.MethodGet, srv.URL+"/internal/v1/external-agents/sec-1/scope", "")
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("scope error = %d %v, want 422", code, body)
	}
}

func TestExternalAgentHandlerSecretaryScopeIncludesOwner(t *testing.T) {
	store, srv := newFakeEAHandler(t)
	store.agents["sec-1"] = &ExternalAgentRecord{Name: "sec-1", Role: "secretary", OwnerHuman: "alice", DelegatedTeams: []string{"deepteam"}, Version: 1}
	store.scopes["sec-1"] = []string{"deepteam"}
	code, body := eaRequest(t, http.MethodGet, srv.URL+"/internal/v1/external-agents/sec-1/scope", "")
	if code != http.StatusOK || body["ownerHuman"] != "alice" || body["role"] != "secretary" {
		t.Fatalf("scope = %d %v", code, body)
	}
}

// --- import dry-run over sqlmock ---------------------------------------------

func TestImportExternalAgentsDryRunListsRolesOwnersTeams(t *testing.T) {
	store, mock := newMockStore(t)
	teamJSON := `{"metadata":{"name":"mobiledev"},"spec":{"admin":{"name":"admin"},"externalAgentMembers":[{"name":"android-dev","role":"worker"}]}}`
	humanJSON := `{"metadata":{"name":"admin"},"spec":{"permissionLevel":1}}`
	// Order is sorted by name: android-dev (worker) then sec-1 (secretary).
	mock.ExpectQuery(`SELECT .* FROM external_agents WHERE name = \? AND deleted_at IS NULL`).
		WithArgs("android-dev").WillReturnRows(sqlmock.NewRows([]string{"c"}))
	mock.ExpectQuery(`SELECT .* FROM teams t LEFT JOIN team_projections`).
		WithArgs("mobiledev").WillReturnRows(teamRowsWithSlug("mobiledev", teamJSON))
	mock.ExpectQuery(`SELECT .* FROM external_agents WHERE name = \? AND deleted_at IS NULL`).
		WithArgs("sec-1").WillReturnRows(sqlmock.NewRows([]string{"c"}))
	mock.ExpectQuery(`SELECT .* FROM humans h LEFT JOIN human_deletions`).
		WithArgs("admin").WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username", "human_json"}).AddRow("h1", "admin", []byte(humanJSON)))

	docs := []json.RawMessage{
		json.RawMessage(`{"metadata":{"name":"android-dev","creationTimestamp":"2026-12-19T00:25:26Z"},"spec":{"name":"android-dev","type":"external","role":"worker","team":"mobiledev","runtime":"qwen-code","matrixHandle":"android-dev"},"status":{"status":"bound","matrixUserId":"@android-dev:matrix","bindingTokenHash":"` + strings.Repeat("d", 64) + `","boundAt":"2026-12-19T00:25:26Z","bindingExpiresAt":"2027-01-18T00:25:26Z","roomIds":["!r1:matrix"]}}`),
		json.RawMessage(`{"metadata":{"name":"sec-1"},"spec":{"name":"sec-1","type":"external","role":"assistant","ownerHuman":"admin","runtime":"qwenpaw","delegatedTeams":["deepteam"]},"status":{"status":"bound","matrixUserId":"@sec-1:matrix","bindingTokenHash":"` + strings.Repeat("e", 64) + `","bindingExpiresAt":"2027-01-16T00:00:00Z","roomIds":["!r2:matrix"]}}`),
	}
	result, err := store.ImportExternalAgents(context.Background(), docs, false)
	if err != nil {
		t.Fatalf("ImportExternalAgents: %v", err)
	}
	if result.Applied || result.Created != 2 || result.Updated != 0 || result.Unchanged != 0 || result.Errors != 0 {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Items) != 2 {
		t.Fatalf("items = %+v", result.Items)
	}
	worker, sec := result.Items[0], result.Items[1]
	if worker.Name != "android-dev" || worker.Action != "create" || worker.Role != "worker" || worker.Team != "mobiledev" ||
		!worker.Bound || !worker.BindingPreserved || worker.Roster != "existing" {
		t.Fatalf("worker item = %+v", worker)
	}
	if sec.Name != "sec-1" || sec.Action != "create" || sec.Role != "secretary" || sec.OwnerHuman != "admin" ||
		sec.Roster != "not_worker" || sec.OwnerMissing || !sec.BindingPreserved {
		t.Fatalf("secretary item = %+v", sec)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("dry-run must not write: %v", err)
	}
}

func TestImportExternalAgentsRejectsReservedRole(t *testing.T) {
	store, mock := newMockStore(t)
	result, err := store.ImportExternalAgents(context.Background(), []json.RawMessage{
		json.RawMessage(`{"metadata":{"name":"bad"},"spec":{"name":"bad","role":"consultant"},"status":{}}`),
	}, false)
	if err != nil {
		t.Fatalf("ImportExternalAgents: %v", err)
	}
	if result.Errors != 1 || len(result.Items) != 1 || result.Items[0].Action != "error" || !strings.Contains(result.Items[0].Error, "reserved") {
		t.Fatalf("result = %+v", result)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("invalid role must not touch the DB: %v", err)
	}
}

// teamRowsWithSlug is teamRows for one arbitrary slug (the import roster check
// queries by slug, not by the positional team-a/team-b names).
func teamRowsWithSlug(slug, spec string) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"team_uid", "team_slug", "display_name", "status", "team_json"}).
		AddRow("team-uid-"+slug, slug, "Team", "Active", []byte(spec))
}
