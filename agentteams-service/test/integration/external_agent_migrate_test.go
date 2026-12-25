package integration

// R3 native ExternalAgent migration gate: res.external_agents DDL + import
// (dry-run, apply, idempotent re-apply) + verify coverage. Runs on a real
// throwaway seekdb/MySQL when AGENTTEAMS_TEST_RES_DSN / AGENTTEAMS_TEST_OPS_DSN
// are set; skipped otherwise (same contract as work_migrate_test.go).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

func eaTestHash(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

func eaTestDoc(name, role, team, owner string, delegated []string, bound bool, rooms []string) string {
	status := "unbound"
	tokenHash := ""
	boundAt := ""
	expires := ""
	if bound {
		status = "bound"
		tokenHash = eaTestHash("token:" + name)
		boundAt = "2026-12-19T00:25:26Z"
		expires = "2027-01-18T00:25:26Z"
	}
	delegatedJSON, _ := json.Marshal(delegated)
	roomsJSON, _ := json.Marshal(rooms)
	if rooms == nil {
		roomsJSON = []byte("[]")
	}
	return fmt.Sprintf(`{"apiVersion":"agentteams.io/v1beta1","kind":"ExternalAgent","metadata":{"name":%q,"creationTimestamp":"2026-12-19T00:25:26Z"},"spec":{"name":%q,"type":"external","role":%q,"runtime":"qwen-code","team":%q,"ownerHuman":%q,"delegatedTeams":%s,"matrixHandle":%q,"joinCodes":[{"codeId":"code-%s","codeHash":%q,"state":"CONSUMED","ttlHours":168,"createdAt":"2026-12-19T00:25:26Z","expiresAt":"2026-12-26T00:25:26Z"}]},"status":{"status":%q,"matrixUserId":%q,"bindingTokenHash":%q,"boundAt":%q,"bindingExpiresAt":%q,"roomIds":%s}}`,
		name, name, role, team, owner, string(delegatedJSON), name, name, eaTestHash("code:"+name),
		status, "@"+name+":matrix", tokenHash, boundAt, expires, string(roomsJSON))
}

// eaTestFixture returns the 2 workers + 4 secretaries shape of the live r185
// inventory (roles/owners/teams match the 2026-12-24 snapshot; hashes/rooms
// are synthetic).
func eaTestFixture() []string {
	return []string{
		eaTestDoc("android-dev", "worker", "mobiledev", "", nil, true, []string{"!mobiledev:matrix"}),
		eaTestDoc("e2e-worker-1217", "worker", "deepteam", "", nil, true, []string{"!deepteam:matrix"}),
		eaTestDoc("e2e-secretary-qp002", "assistant", "", "admin", nil, true, []string{"!deepteam:matrix", "!t1:matrix", "!t2:matrix", "!t3:matrix"}),
		eaTestDoc("e2e-secretary-qp002b", "assistant", "", "admin", nil, true, []string{"!deepteam:matrix", "!t1:matrix", "!t2:matrix", "!t3:matrix"}),
		eaTestDoc("e2e-secretary-qp003", "assistant", "", "l2-tester", []string{"deepteam"}, true, []string{"!deepteam:matrix"}),
		eaTestDoc("e2e-secretary-1217", "assistant", "", "l2-tester", nil, false, nil),
	}
}

func eaTestTeamDoc(name, admin string, humanMembers ...string) string {
	members := make([]string, 0, len(humanMembers))
	for _, h := range humanMembers {
		members = append(members, fmt.Sprintf(`{"name":%q}`, h))
	}
	worker := "android-dev"
	if name == "deepteam" {
		worker = "e2e-worker-1217"
	}
	return fmt.Sprintf(`{"apiVersion":"agentteams.io/v1beta1","kind":"Team","metadata":{"name":%q},"spec":{"teamName":%q,"admin":{"name":%q},"humanMembers":[%s],"externalAgentMembers":[{"name":%q,"role":"worker"}]},"status":{"phase":"Active"}}`,
		name, name, admin, strings.Join(members, ","), worker)
}

func writeEAFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func TestExternalAgentMigrateImportVerify(t *testing.T) {
	resDSN, opsDSN := os.Getenv("AGENTTEAMS_TEST_RES_DSN"), os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if resDSN == "" || opsDSN == "" {
		t.Skip("integration: AGENTTEAMS_TEST_RES_DSN / AGENTTEAMS_TEST_OPS_DSN not set")
	}
	ctx := context.Background()
	lg := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if err := db.Migrate(ctx, resDSN, opsDSN, "it-ea", lg); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	res, err := db.Open(ctx, resDSN)
	if err != nil {
		t.Fatalf("open res: %v", err)
	}
	defer res.Close()
	store := resources.NewSQLStore(res)

	// Idempotent reruns: remove only this test's six EA rows and its two
	// team/two human fixtures (never other tests' data). The same reset runs
	// at the end so later tests do not inherit this fixture.
	reset := []string{
		`DELETE FROM external_agents WHERE name IN ('android-dev','e2e-worker-1217','e2e-secretary-qp002','e2e-secretary-qp002b','e2e-secretary-qp003','e2e-secretary-1217')`,
		`DELETE FROM human_teams WHERE human_uid IN (SELECT human_uid FROM humans WHERE username IN ('admin','l2-tester'))`,
		`DELETE FROM human_workers WHERE human_uid IN (SELECT human_uid FROM humans WHERE username IN ('admin','l2-tester'))`,
		`DELETE FROM humans WHERE username IN ('admin','l2-tester')`,
		`DELETE FROM team_projections WHERE team_uid IN (SELECT team_uid FROM teams WHERE team_slug IN ('mobiledev','deepteam'))`,
		`DELETE FROM team_deletions WHERE team_uid IN (SELECT team_uid FROM teams WHERE team_slug IN ('mobiledev','deepteam'))`,
		`DELETE FROM teams WHERE team_slug IN ('mobiledev','deepteam')`,
	}
	for _, stmt := range reset {
		if _, err := res.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("reset fixture: %v", err)
		}
	}
	t.Cleanup(func() {
		for _, stmt := range reset {
			if _, err := res.ExecContext(context.Background(), stmt); err != nil {
				t.Logf("cleanup fixture %q: %v", stmt, err)
			}
		}
	})

	// DDL: role is NOT NULL with no default (role is explicit, no implicit
	// worker/assistant default). delegated_teams_json is its own column.
	var isNullable, columnDefault string
	if err := res.QueryRowContext(ctx,
		`SELECT IS_NULLABLE, COALESCE(COLUMN_DEFAULT, '') FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'external_agents' AND column_name = 'role'`).
		Scan(&isNullable, &columnDefault); err != nil {
		t.Fatalf("role column metadata: %v", err)
	}
	if isNullable != "NO" || columnDefault != "" {
		t.Fatalf("role column = nullable:%s default:%q, want NOT NULL with no default", isNullable, columnDefault)
	}
	var delegatedCols int
	if err := res.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'external_agents' AND column_name IN ('agent_uid','name','team_uid','team_key','runtime','role','display_name','status','bound_until','matrix_user_id','binding_token_hash','owner_human','delegated_teams_json','join_codes_json','binding_json','rooms_json','metadata_json','version','created_at','updated_at','deleted_at')`).
		Scan(&delegatedCols); err != nil {
		t.Fatalf("column count: %v", err)
	}
	if delegatedCols != 21 {
		t.Fatalf("external_agents columns = %d, want 21", delegatedCols)
	}

	// Seed the ownership chain first (humans + teams), as the cutover chain
	// does: humans -> teams -> external agents.
	humans := []json.RawMessage{
		json.RawMessage(`{"metadata":{"name":"admin"},"spec":{"displayName":"Admin","permissionLevel":1},"status":{}}`),
		json.RawMessage(`{"metadata":{"name":"l2-tester"},"spec":{"displayName":"L2","permissionLevel":2,"accessibleTeams":["deepteam"]},"status":{}}`),
	}
	teams := []json.RawMessage{
		json.RawMessage(eaTestTeamDoc("mobiledev", "admin")),
		json.RawMessage(eaTestTeamDoc("deepteam", "admin", "l2-tester")),
	}
	if _, err := store.ImportHumans(ctx, humans); err != nil {
		t.Fatalf("import humans: %v", err)
	}
	teamRes, err := store.ImportTeams(ctx, teams)
	if err != nil || len(teamRes.Errors) > 0 {
		t.Fatalf("import teams: %v errors=%v", err, teamRes.Errors)
	}

	rawDocs := eaTestFixture()
	docs := make([]json.RawMessage, 0, len(rawDocs))
	for _, raw := range rawDocs {
		docs = append(docs, json.RawMessage(raw))
	}

	// 1) Dry-run: classifies all six, no writes.
	before, err := store.ListExternalAgents(ctx)
	if err != nil {
		t.Fatalf("list before: %v", err)
	}
	if len(before) != 0 {
		t.Fatalf("external_agents not empty before import: %d", len(before))
	}
	dry, err := store.ImportExternalAgents(ctx, docs, false)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if dry.Applied || dry.Created != 6 || dry.Updated != 0 || dry.Errors != 0 || dry.Unchanged != 0 {
		t.Fatalf("dry-run result = %+v", dry)
	}
	afterDry, _ := store.ListExternalAgents(ctx)
	if len(afterDry) != 0 {
		t.Fatalf("dry-run wrote %d rows", len(afterDry))
	}
	roles := map[string]int{}
	for _, item := range dry.Items {
		roles[item.Role]++
		if item.OwnerHuman == "" && item.Role == "secretary" {
			t.Errorf("%s: secretary without ownerHuman", item.Name)
		}
		if item.Team == "" && item.Role == "worker" {
			t.Errorf("%s: worker without team", item.Name)
		}
	}
	if roles["worker"] != 2 || roles["secretary"] != 4 {
		t.Fatalf("dry-run role split = %v, want 2 workers + 4 secretaries", roles)
	}

	// 2) Apply: six rows, canonical roles, binding/rooms/team preserved.
	applied, err := store.ImportExternalAgents(ctx, docs, true)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied.Created != 6 || applied.Errors != 0 {
		t.Fatalf("apply result = %+v", applied)
	}
	all, err := store.ListExternalAgents(ctx)
	if err != nil || len(all) != 6 {
		t.Fatalf("list after apply = %d, %v", len(all), err)
	}
	byName := map[string]*resources.ExternalAgentRecord{}
	for _, rec := range all {
		byName[rec.Name] = rec
	}
	android := byName["android-dev"]
	if android == nil || android.Role != "worker" || android.TeamKey != "mobiledev" || android.TeamUID == "" ||
		android.Status != "bound" || android.BindingTokenHash != eaTestHash("token:android-dev") ||
		len(android.Rooms) != 1 || android.Binding.BindingExpiresAt != "2027-01-18T00:25:26Z" {
		t.Fatalf("android-dev not preserved: %+v", android)
	}
	// The 14-task linkage is by assignee_id = EA name; the name is unchanged
	// and the binding token hash (what bt- authenticates) is byte-identical.
	sec := byName["e2e-secretary-qp003"]
	if sec == nil || sec.Role != "secretary" || sec.OwnerHuman != "l2-tester" || len(sec.DelegatedTeams) != 1 || sec.DelegatedTeams[0] != "deepteam" || sec.BindingTokenHash != eaTestHash("token:e2e-secretary-qp003") {
		t.Fatalf("qp003 secretary not preserved: %+v", sec)
	}
	unbound := byName["e2e-secretary-1217"]
	if unbound == nil || unbound.Role != "secretary" || unbound.Status != "unbound" || unbound.BindingTokenHash != "" || unbound.BoundUntil != nil {
		t.Fatalf("unbound secretary should stay unbound with no fabricated binding: %+v", unbound)
	}

	// 3) Idempotent re-apply: all six unchanged.
	again, err := store.ImportExternalAgents(ctx, docs, true)
	if err != nil {
		t.Fatalf("re-apply: %v", err)
	}
	if again.Created != 0 || again.Updated != 0 || again.Unchanged != 6 || again.Errors != 0 {
		t.Fatalf("re-apply result = %+v", again)
	}

	// 4) Scope: worker follows team+roster; secretary follows owner ∩ delegated.
	teamsScope, err := store.ExternalAgentTeamScope(ctx, "android-dev")
	if err != nil || len(teamsScope) != 1 || teamsScope[0] != "mobiledev" {
		t.Fatalf("android-dev scope = %v, %v", teamsScope, err)
	}
	secScope, err := store.ExternalAgentTeamScope(ctx, "e2e-secretary-qp003")
	if err != nil || len(secScope) != 1 || secScope[0] != "deepteam" {
		t.Fatalf("qp003 scope = %v, %v", secScope, err)
	}
	adminScope, err := store.ExternalAgentTeamScope(ctx, "e2e-secretary-qp002")
	if err != nil || len(adminScope) != 2 {
		t.Fatalf("admin-owned secretary scope = %v, %v (L1 owner sees both teams)", adminScope, err)
	}

	// 5) Verify: the export directory (six legacy classes + externalAgents)
	// reconciles cleanly against res.external_agents, with EA no longer
	// reported not_covered.
	dir := t.TempDir()
	writeEAFile(t, dir, "manifest.json", `{"exportedAt":"2026-12-25T00:00:00Z","namespace":"default","counts":{"workers":0,"teams":2,"humans":2,"managers":0,"loops":0,"modelAccessTables":0,"externalAgents":6}}`)
	writeEAFile(t, dir, "workers.json", `{"items":[]}`)
	writeEAFile(t, dir, "teams.json", `{"items":[`+eaTestTeamDoc("mobiledev", "admin")+`,`+eaTestTeamDoc("deepteam", "admin", "l2-tester")+`]}`)
	writeEAFile(t, dir, "humans.json", `{"items":[`+string(humans[0])+`,`+string(humans[1])+`]}`)
	writeEAFile(t, dir, "managers.json", `{"items":[]}`)
	writeEAFile(t, dir, "loops.json", `{"items":[]}`)
	writeEAFile(t, dir, "model-access-tables.json", `{"items":[]}`)
	writeEAFile(t, dir, "external-agents.json", `{"items":[`+strings.Join(rawDocs, ",")+`]}`)
	exp, err := resources.LoadMigrationExport(dir)
	if err != nil {
		t.Fatalf("LoadMigrationExport: %v", err)
	}
	report, err := store.VerifyMigration(ctx, exp, resources.VerifyOptions{Strict: true})
	if err != nil {
		t.Fatalf("VerifyMigration: %v", err)
	}
	if !report.OK || len(report.Differences) != 0 {
		t.Fatalf("verify not clean: ok=%v diffs=%+v", report.OK, report.Differences)
	}
	if report.ExternalAgents.Status != "ok" || report.ExternalAgents.Count != 6 || report.ExternalAgents.DBCount != 6 {
		t.Fatalf("externalAgents report = %+v", report.ExternalAgents)
	}
	for _, item := range report.ExternalAgents.Items {
		if item.Role != "worker" && item.Role != "secretary" {
			t.Errorf("verify item %s role = %q, want canonical worker/secretary", item.Name, item.Role)
		}
	}
	if report.Counts["externalAgents"].Export != 6 || report.Counts["externalAgents"].Manifest != 6 {
		t.Fatalf("counts = %+v", report.Counts["externalAgents"])
	}
}
