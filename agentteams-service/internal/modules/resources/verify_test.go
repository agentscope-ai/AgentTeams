package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

func writeVerifyFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func newVerifyCleanFixture(t *testing.T) (string, *verifySnapshot) {
	t.Helper()
	teamUID, err := NewTeamUID()
	if err != nil {
		t.Fatalf("NewTeamUID: %v", err)
	}
	humanUID, err := NewTeamUID()
	if err != nil {
		t.Fatalf("NewTeamUID: %v", err)
	}
	managerUID, err := NewTeamUID()
	if err != nil {
		t.Fatalf("NewTeamUID: %v", err)
	}
	tableUID, err := NewTeamUID()
	if err != nil {
		t.Fatalf("NewTeamUID: %v", err)
	}
	workerRaw := `{"metadata":{"name":"w1"},"spec":{"model":"m","runtime":"openclaw","soul":"s"},"status":{"phase":"Pending"}}`
	teamRaw := fmt.Sprintf(`{"metadata":{"name":"team-a","annotations":{"agentteams.io/team-id":%q}},"spec":{"teamName":"Team A","workerMembers":[{"name":"w1","role":"team_leader"}]},"status":{"phase":"Active"}}`, teamUID)
	humanRaw := fmt.Sprintf(`{"metadata":{"name":"alice","annotations":{"agentteams.io/human-id":%q}},"spec":{"displayName":"Alice","accessibleTeams":["team-a"],"accessibleWorkers":["w1"]}}`, humanUID)
	managerRaw := `{"metadata":{"name":"default"},"spec":{"model":"m"}}`
	tableRaw := fmt.Sprintf(`{"metadata":{"name":"tab-1","annotations":{"agentteams.io/table-id":%q}},"spec":{"main":{"entries":[{"provider":"p","model":"m"}]}}}`, tableUID)
	eaRaw := `{"apiVersion":"agentteams.io/v1beta1","kind":"ExternalAgent","metadata":{"name":"ea1"},"spec":{"name":"ea1","type":"external","runtime":"qwen-code","team":"team-a","role":"worker","matrixHandle":"ea1","displayName":"EA One","joinCodes":[{"codeId":"c1","codeHash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","state":"CONSUMED","ttlHours":168,"createdAt":"2026-12-19T00:00:00Z","expiresAt":"2026-12-26T00:00:00Z"}]},"status":{"status":"bound","matrixUserId":"@ea1:matrix","bindingTokenHash":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","boundAt":"2026-12-19T00:00:00Z","bindingExpiresAt":"2027-01-18T00:00:00Z","roomIds":["!r1:matrix"]}}`

	dir := t.TempDir()
	writeVerifyFile(t, dir, "manifest.json",
		`{"exportedAt":"2026-12-21T00:00:00Z","namespace":"default","counts":{"workers":1,"teams":1,"humans":1,"managers":1,"loops":0,"modelAccessTables":1,"externalAgents":1}}`)
	writeVerifyFile(t, dir, "workers.json", `{"items":[`+workerRaw+`]}`)
	writeVerifyFile(t, dir, "teams.json", `{"items":[`+teamRaw+`]}`)
	writeVerifyFile(t, dir, "humans.json", `{"items":[`+humanRaw+`]}`)
	writeVerifyFile(t, dir, "managers.json", `{"items":[`+managerRaw+`]}`)
	writeVerifyFile(t, dir, "loops.json", `{"items":[]}`)
	writeVerifyFile(t, dir, "model-access-tables.json", `{"items":[`+tableRaw+`]}`)
	writeVerifyFile(t, dir, "external-agents.json", `{"items":[`+eaRaw+`]}`)

	snap := &verifySnapshot{
		workers: map[string]*Worker{
			"w1": {Name: "w1", Model: "m", Runtime: "openclaw", Soul: "s", ContainerManaged: true, ObservedPhase: "Pending"},
		},
		teams: map[string]*TeamRecord{
			"team-a": {TeamUID: teamUID, Slug: "team-a", DisplayName: "Team A", Status: "Active", Document: []byte(teamRaw)},
		},
		humans: map[string]*HumanRecord{
			"alice": {HumanUID: humanUID, Username: "alice", Document: []byte(humanRaw)},
		},
		managers: map[string]*ManagerRecord{
			"default": {ManagerUID: managerUID, Name: "default", Document: []byte(managerRaw)},
		},
		tables: map[string]*ModelAccessTableRecord{
			"tab-1": {TableUID: tableUID, Name: "tab-1", Document: []byte(tableRaw)},
		},
		externalAgents: map[string]*ExternalAgentRecord{
			"ea1": {
				AgentUID: "ea-uid-1", Name: "ea1", TeamKey: "team-a", Runtime: "qwen-code",
				Role: "worker", DisplayName: "EA One", Status: "bound",
				MatrixUserID: "@ea1:matrix", BindingTokenHash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				JoinCodes: []ExternalAgentJoinCode{{
					CodeID: "c1", CodeHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					State: "CONSUMED", TTLHours: 168, CreatedAt: "2026-12-19T00:00:00Z", ExpiresAt: "2026-12-26T00:00:00Z",
				}},
				Binding:  ExternalAgentBinding{BoundAt: "2026-12-19T00:00:00Z", BindingExpiresAt: "2027-01-18T00:00:00Z"},
				Metadata: ExternalAgentMetadata{Type: "external", MatrixHandle: "ea1"},
				Rooms:    []string{"!r1:matrix"},
			},
		},
		memberships: map[string]*WorkerMembership{
			"w1": {WorkerName: "w1", TeamUID: teamUID, TeamSlug: "team-a", Role: "team_leader"},
		},
		humanAccess: map[string]*HumanAccess{
			humanUID: {Teams: []string{"team-a"}, Workers: []string{"w1"}},
		},
	}
	return dir, snap
}

func TestLoadMigrationExport(t *testing.T) {
	dir := t.TempDir()
	writeVerifyFile(t, dir, "manifest.json",
		`{"exportedAt":"2026-12-21T00:00:00Z","namespace":"default","counts":{"workers":0,"teams":0,"humans":0,"managers":0,"loops":1,"modelAccessTables":0,"externalAgents":1}}`)
	writeVerifyFile(t, dir, "loops.json",
		`{"items":[{"metadata":{"name":"loop-a"},"spec":{"taskID":"t1","teamName":"team-a","loopType":"cron","schedule":"* * * * *"},"status":{"state":"active"}}]}`)
	writeVerifyFile(t, dir, "external-agents.json",
		`[{"metadata":{"name":"assistant"},"spec":{"ownerHuman":"alice","role":"assistant","type":"external"},"status":{"status":"bound"}}]`)
	exp, err := LoadMigrationExport(dir)
	if err != nil {
		t.Fatalf("LoadMigrationExport: %v", err)
	}
	if len(exp.Loops) != 1 || !exp.ExternalAgentsPresent || len(exp.ExternalAgents) != 1 {
		t.Fatalf("unexpected export: loops=%d externalPresent=%v external=%d",
			len(exp.Loops), exp.ExternalAgentsPresent, len(exp.ExternalAgents))
	}
}

func TestLoadMigrationExportRejectsMissingResourceFile(t *testing.T) {
	dir := t.TempDir()
	writeVerifyFile(t, dir, "manifest.json", `{"counts":{"workers":1}}`)
	if _, err := LoadMigrationExport(dir); err == nil || !strings.Contains(err.Error(), "workers.json") {
		t.Fatalf("LoadMigrationExport error = %v, want missing workers.json", err)
	}
}

func TestBuildVerifyReportClean(t *testing.T) {
	dir, snap := newVerifyCleanFixture(t)
	exp, err := LoadMigrationExport(dir)
	if err != nil {
		t.Fatalf("LoadMigrationExport: %v", err)
	}
	report, err := buildVerifyReport(exp, snap, VerifyOptions{})
	if err != nil {
		t.Fatalf("buildVerifyReport: %v", err)
	}
	if !report.OK || len(report.Differences) != 0 {
		t.Fatalf("report not clean: ok=%v diffs=%+v", report.OK, report.Differences)
	}
	if report.Loops.Status != "none" || report.ExternalAgents.Status != "ok" {
		t.Fatalf("loop/external status = %q/%q", report.Loops.Status, report.ExternalAgents.Status)
	}
	if report.ExternalAgents.Count != 1 || report.ExternalAgents.DBCount != 1 || report.Counts["externalAgents"].Export != 1 {
		t.Fatalf("external agents report = %+v counts=%+v", report.ExternalAgents, report.Counts["externalAgents"])
	}
	if report.Summary.ExportItems != 6 || report.Summary.DBActiveItems != 6 {
		t.Fatalf("summary = %+v", report.Summary)
	}
}

func TestBuildVerifyReportReportsDifferences(t *testing.T) {
	dir, snap := newVerifyCleanFixture(t)
	exp, err := LoadMigrationExport(dir)
	if err != nil {
		t.Fatalf("LoadMigrationExport: %v", err)
	}
	humanUID := snap.humans["alice"].HumanUID
	otherTeamUID, err := NewTeamUID()
	if err != nil {
		t.Fatalf("NewTeamUID: %v", err)
	}
	otherTableUID, err := NewTeamUID()
	if err != nil {
		t.Fatalf("NewTeamUID: %v", err)
	}
	snap.workers["w1"].Model = "other"
	snap.teams["team-a"].TeamUID = otherTeamUID
	snap.memberships["w1"].TeamUID = otherTeamUID
	snap.humans["alice"].Document = []byte(strings.Replace(string(snap.humans["alice"].Document), "Alice", "Alicia", 1))
	snap.humanAccess[humanUID].Teams = []string{"team-b"}
	snap.tables["tab-1"].TableUID = otherTableUID
	snap.managers["default"].Document = []byte(`{"metadata":{"name":"default"},"spec":{"model":"other"}}`)
	snap.teams["team-extra"] = &TeamRecord{TeamUID: otherTeamUID, Slug: "team-extra"}
	exp.Teams = append(exp.Teams, json.RawMessage(`{"metadata":{"name":"team-b"},"spec":{"teamName":"Team B"},"status":{"phase":"Pending"}}`))
	exp.Counts["teams"] = 2
	exp.Counts["workers"] = 2

	report, err := buildVerifyReport(exp, snap, VerifyOptions{})
	if err != nil {
		t.Fatalf("buildVerifyReport: %v", err)
	}
	if report.OK {
		t.Fatal("report unexpectedly ok")
	}
	want := map[string]bool{
		"workers|field_mismatch|w1":                         true,
		"teams|uid_mismatch|team-a":                         true,
		"teams|missing_in_db|team-b":                        true,
		"teams|unexpected_in_db|team-extra":                 true,
		"humans|field_mismatch|alice":                       true,
		"humanTeams|relation_missing_in_db|alice/team-a":    true,
		"humanTeams|relation_unexpected_in_db|alice/team-b": true,
		"managers|field_mismatch|default":                   true,
		"modelAccessTables|uid_mismatch|tab-1":              true,
		"manifest|count_mismatch|workers":                   true,
	}
	got := map[string]bool{}
	for _, d := range report.Differences {
		got[d.Resource+"|"+d.Kind+"|"+d.Name] = true
	}
	for key := range want {
		if !got[key] {
			t.Errorf("missing difference %s; got %v", key, report.Differences)
		}
	}
	for _, d := range report.Differences {
		if strings.Contains(d.Detail, "Alice") || strings.Contains(d.Detail, "Alicia") {
			t.Fatalf("report leaked a field value: %+v", d)
		}
	}
}

func TestBuildVerifyReportStrictPromotesUnmigrated(t *testing.T) {
	dir, snap := newVerifyCleanFixture(t)
	exp, err := LoadMigrationExport(dir)
	if err != nil {
		t.Fatalf("LoadMigrationExport: %v", err)
	}
	exp.Loops = append(exp.Loops, json.RawMessage(`{"metadata":{"name":"loop-a"},"spec":{"taskID":"t1","teamName":"team-a","loopType":"cron","schedule":"* * * * *"},"status":{"state":"active"}}`))
	exp.Counts["loops"] = 1
	nonStrict, err := buildVerifyReport(exp, snap, VerifyOptions{})
	if err != nil {
		t.Fatalf("buildVerifyReport non-strict: %v", err)
	}
	if !nonStrict.OK || nonStrict.Loops.Status != "unmigrated" {
		t.Fatalf("non-strict report = ok=%v loops=%+v diffs=%+v", nonStrict.OK, nonStrict.Loops, nonStrict.Differences)
	}
	strict, err := buildVerifyReport(exp, snap, VerifyOptions{Strict: true})
	if err != nil {
		t.Fatalf("buildVerifyReport strict: %v", err)
	}
	if strict.OK {
		t.Fatal("strict report unexpectedly ok")
	}
	var sawLoop bool
	for _, d := range strict.Differences {
		if d.Resource == "loops" && d.Kind == "unmigrated" && d.Name == "loop-a" {
			sawLoop = true
		}
		if d.Resource == "externalAgents" && d.Kind == "not_covered" {
			t.Fatalf("EA is migrated and must not be reported not_covered: %+v", d)
		}
	}
	if !sawLoop {
		t.Fatalf("strict differences = %+v", strict.Differences)
	}

	// R3: an EA present in the export but missing from res.external_agents is
	// a difference in BOTH modes (not just -strict), and the EA report flips
	// to mismatch with the DB count.
	exp.ExternalAgents = append(exp.ExternalAgents, json.RawMessage(`{"metadata":{"name":"assistant"},"spec":{"ownerHuman":"alice","role":"assistant","type":"external"},"status":{"status":"bound"}}`))
	exp.Counts["externalAgents"] = 2
	nonStrictEA, err := buildVerifyReport(exp, snap, VerifyOptions{})
	if err != nil {
		t.Fatalf("buildVerifyReport non-strict EA: %v", err)
	}
	if nonStrictEA.OK || nonStrictEA.ExternalAgents.Status != "mismatch" || nonStrictEA.ExternalAgents.Count != 2 || nonStrictEA.ExternalAgents.DBCount != 1 {
		t.Fatalf("EA report = ok=%v ea=%+v", nonStrictEA.OK, nonStrictEA.ExternalAgents)
	}
	var sawMissing bool
	for _, d := range nonStrictEA.Differences {
		if d.Resource == "externalAgents" && d.Kind == "missing_in_db" && d.Name == "assistant" {
			sawMissing = true
		}
		if d.Resource == "externalAgents" && d.Kind == "not_covered" {
			t.Fatalf("covered external agents still reported not_covered: %+v", nonStrictEA.Differences)
		}
	}
	if !sawMissing {
		t.Fatalf("missing EA difference not reported: %+v", nonStrictEA.Differences)
	}
}

func TestBuildVerifyReportExternalAgentFieldMismatch(t *testing.T) {
	dir, snap := newVerifyCleanFixture(t)
	exp, err := LoadMigrationExport(dir)
	if err != nil {
		t.Fatalf("LoadMigrationExport: %v", err)
	}
	// Mutate the DB row: binding hash, status and a join code state differ.
	ea := snap.externalAgents["ea1"]
	ea.Status = "unbound"
	ea.BindingTokenHash = ""
	ea.JoinCodes[0].State = "REVOKED"
	ea.Rooms = nil
	report, err := buildVerifyReport(exp, snap, VerifyOptions{})
	if err != nil {
		t.Fatalf("buildVerifyReport: %v", err)
	}
	if report.OK || report.ExternalAgents.Status != "mismatch" {
		t.Fatalf("report = ok=%v ea=%+v", report.OK, report.ExternalAgents)
	}
	want := map[string]bool{
		"externalAgents|field_mismatch|ea1": true,
	}
	got := map[string]bool{}
	for _, d := range report.Differences {
		got[d.Resource+"|"+d.Kind+"|"+d.Name] = true
	}
	for key := range want {
		if !got[key] {
			t.Fatalf("missing difference %s; got %+v", key, report.Differences)
		}
	}
	var details []string
	for _, d := range report.Differences {
		details = append(details, d.Detail)
	}
	joined := strings.Join(details, " ")
	for _, path := range []string{"status.status", "status.bindingTokenHash", "spec.joinCodes[c1].state", "status.roomIds"} {
		if !strings.Contains(joined, path) {
			t.Errorf("field mismatch detail missing %q: %s", path, joined)
		}
	}
	// The report must never leak the token hash value.
	for _, d := range report.Differences {
		if strings.Contains(d.Detail, "bbbbbbbb") {
			t.Fatalf("report leaked binding token hash: %+v", d)
		}
	}
}

func TestVerifyMigrationEmptySnapshot(t *testing.T) {
	store, mock := newMockStore(t)
	dir := t.TempDir()
	writeVerifyFile(t, dir, "manifest.json", `{"counts":{"workers":0,"teams":0,"humans":0,"managers":0,"loops":0,"modelAccessTables":0}}`)
	exp, err := LoadMigrationExport(dir)
	if err != nil {
		t.Fatalf("LoadMigrationExport: %v", err)
	}
	mock.ExpectQuery("SELECT .* FROM workers WHERE deleted_at IS NULL ORDER BY name ASC").
		WillReturnRows(sqlmock.NewRows(workerColumnNames()))
	mock.ExpectQuery("SELECT .* FROM teams t LEFT JOIN team_projections").
		WillReturnRows(sqlmock.NewRows([]string{"team_uid", "team_slug", "display_name", "status", "team_json"}))
	mock.ExpectQuery("SELECT .* FROM humans h LEFT JOIN human_deletions").
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username", "human_json"}))
	mock.ExpectQuery("SELECT manager_uid, name, manager_json FROM managers WHERE deleted_at IS NULL ORDER BY name ASC").
		WillReturnRows(sqlmock.NewRows([]string{"manager_uid", "name", "manager_json"}))
	mock.ExpectQuery("SELECT table_uid, name, table_json FROM model_access_tables WHERE deleted_at IS NULL ORDER BY name ASC").
		WillReturnRows(sqlmock.NewRows([]string{"table_uid", "name", "table_json"}))
	mock.ExpectQuery("SELECT worker_name, team_uid, team_slug, role FROM worker_memberships").
		WillReturnRows(sqlmock.NewRows([]string{"worker_name", "team_uid", "team_slug", "role"}))
	mock.ExpectQuery("SELECT human_uid, team_slug FROM human_teams ORDER BY human_uid, team_slug").
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "team_slug"}))
	mock.ExpectQuery("SELECT human_uid, worker_name FROM human_workers ORDER BY human_uid, worker_name").
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "worker_name"}))
	mock.ExpectQuery("SELECT .* FROM external_agents WHERE deleted_at IS NULL ORDER BY name ASC").
		WillReturnRows(sqlmock.NewRows([]string{"agent_uid", "name", "team_uid", "team_key", "runtime", "role", "display_name", "status", "bound_until", "matrix_user_id", "binding_token_hash", "owner_human", "join_codes_json", "binding_json", "rooms_json", "metadata_json", "version", "created_at", "updated_at", "deleted_at"}))

	report, err := store.VerifyMigration(context.Background(), exp, VerifyOptions{})
	if err != nil {
		t.Fatalf("VerifyMigration: %v", err)
	}
	if !report.OK || len(report.Differences) != 0 {
		t.Fatalf("report = %+v", report)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestVerifyMigrationPropagatesQueryError(t *testing.T) {
	store, mock := newMockStore(t)
	dir := t.TempDir()
	writeVerifyFile(t, dir, "manifest.json", `{"counts":{}}`)
	exp, err := LoadMigrationExport(dir)
	if err != nil {
		t.Fatalf("LoadMigrationExport: %v", err)
	}
	mock.ExpectQuery("SELECT .* FROM workers WHERE deleted_at IS NULL ORDER BY name ASC").
		WillReturnError(errors.New("boom"))
	if _, err := store.VerifyMigration(context.Background(), exp, VerifyOptions{}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("VerifyMigration error = %v, want boom", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestListHumanAccess(t *testing.T) {
	store, mock := newMockStore(t)
	mock.ExpectQuery("SELECT human_uid, team_slug FROM human_teams ORDER BY human_uid, team_slug").
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "team_slug"}).
			AddRow("human-a", "team-a").
			AddRow("human-a", "team-b").
			AddRow("human-b", "team-c"))
	mock.ExpectQuery("SELECT human_uid, worker_name FROM human_workers ORDER BY human_uid, worker_name").
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "worker_name"}).
			AddRow("human-a", "worker-a").
			AddRow("human-b", "worker-b"))
	access, err := store.ListHumanAccess(context.Background())
	if err != nil {
		t.Fatalf("ListHumanAccess: %v", err)
	}
	if got := access["human-a"].Teams; len(got) != 2 || got[0] != "team-a" || got[1] != "team-b" {
		t.Fatalf("human-a teams = %v", got)
	}
	if got := access["human-a"].Workers; len(got) != 1 || got[0] != "worker-a" {
		t.Fatalf("human-a workers = %v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestListModelAccessTablesIncludesIdentity(t *testing.T) {
	store, mock := newMockStore(t)
	mock.ExpectQuery("SELECT table_uid, name, table_json FROM model_access_tables WHERE deleted_at IS NULL ORDER BY name ASC").
		WillReturnRows(sqlmock.NewRows([]string{"table_uid", "name", "table_json"}).
			AddRow("table-uid", "tab-1", []byte(`{"metadata":{"name":"tab-1"},"spec":{}}`)))
	records, err := store.ListModelAccessTables(context.Background())
	if err != nil {
		t.Fatalf("ListModelAccessTables: %v", err)
	}
	if len(records) != 1 || records[0].TableUID != "table-uid" || records[0].Name != "tab-1" {
		t.Fatalf("records = %+v", records)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestVerifyReportDigestStable(t *testing.T) {
	dir, snap := newVerifyCleanFixture(t)
	exp, err := LoadMigrationExport(dir)
	if err != nil {
		t.Fatalf("LoadMigrationExport: %v", err)
	}
	report, err := buildVerifyReport(exp, snap, VerifyOptions{})
	if err != nil {
		t.Fatalf("buildVerifyReport: %v", err)
	}
	first, err := report.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	second, err := report.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	if first != second {
		t.Fatalf("digest changed: %s != %s", first, second)
	}
	report.Differences = append(report.Differences, VerifyDifference{Resource: "teams", Kind: "missing_in_db", Name: "x"})
	changed, err := report.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	if changed == first {
		t.Fatalf("digest did not change after difference: %s", changed)
	}
}
