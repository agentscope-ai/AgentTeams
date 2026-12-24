//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
	gomysql "github.com/go-sql-driver/mysql"
)

// splitWorkSQL splits the small DDL files used by the artifact registry
// upgrade test on ";" after dropping "--" comment lines (0041's comment
// contains a semicolon; the kernel runner's splitStatements is the
// production splitter and handles this case).
func splitWorkSQL(t *testing.T, raw []byte) []string {
	t.Helper()
	var body strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		body.WriteString(line)
		body.WriteByte('\n')
	}
	parts := strings.Split(body.String(), ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

func applyWorkSQL(t *testing.T, ctx context.Context, wdb *sql.DB, file string) {
	t.Helper()
	raw, err := migrations.SQL(migrations.WorkSQL, "work", file)
	if err != nil {
		t.Fatalf("read migration %s: %v", file, err)
	}
	for i, stmt := range splitWorkSQL(t, raw) {
		if _, err := wdb.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("apply %s statement %d: %v", file, i, err)
		}
	}
}

// TestArtifactRegistryMigrationPre0065Rows pins the 0065 upgrade contract on
// a real database: a table created by 0007/0041 (the live shape) with rows
// already present keeps its content_ref_json and is backfilled to
// scope_kind='task', scope_id=task_id with the file/active declared_flag=0
// defaults; after the ALTER, a project-scope row with task_id NULL inserts and
// reads back; and an old-shaped insert (no new columns) still gets the column
// defaults. It uses its own scratch database so it cannot disturb the shared
// work schema used by the rest of the integration suite.
func TestArtifactRegistryMigrationPre0065Rows(t *testing.T) {
	resDSN, opsDSN := os.Getenv("AGENTTEAMS_TEST_RES_DSN"), os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if resDSN == "" || opsDSN == "" {
		t.Skip("integration: AGENTTEAMS_TEST_RES_DSN / AGENTTEAMS_TEST_OPS_DSN not set")
	}
	ctx := context.Background()

	res, err := db.Open(ctx, resDSN)
	if err != nil {
		t.Fatalf("open res: %v", err)
	}
	defer res.Close()
	const scratch = "work_r3_registry"
	if _, err := res.ExecContext(ctx, "DROP DATABASE IF EXISTS "+scratch); err != nil {
		t.Fatalf("drop scratch schema: %v", err)
	}
	if _, err := res.ExecContext(ctx, "CREATE DATABASE "+scratch); err != nil {
		t.Fatalf("create scratch schema: %v", err)
	}
	defer func() {
		_, _ = res.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+scratch)
	}()

	cfg, err := gomysql.ParseDSN(resDSN)
	if err != nil {
		t.Fatalf("parse res dsn: %v", err)
	}
	cfg.DBName = scratch
	wdb, err := db.Open(ctx, cfg.FormatDSN())
	if err != nil {
		t.Fatalf("open scratch schema: %v", err)
	}
	defer wdb.Close()

	// Pre-0065 shape: 0007 CREATE TABLE, 0041 storage refs.
	applyWorkSQL(t, ctx, wdb, "0007-task-artifacts.sql")
	applyWorkSQL(t, ctx, wdb, "0041-task-artifact-storage-refs.sql")

	const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const projectUID = "proj-registry-test-0000001" // CHAR(26)
	if len(projectUID) != 26 {
		t.Fatalf("fixture project uid length = %d, want 26", len(projectUID))
	}
	oldRef := `{"kind":"object","provider":"minio","bucket":"b","object_key":"legacy/old/report.md","sha256":"` + sha + `","size":42}`
	now := time.Now().UTC()
	insertOld := `INSERT INTO task_artifacts (artifact_id, task_id, team_uid, project_uid, name, object_key, size, version, sha256, content_type, content_ref_json, source, registered_by_type, registered_by_id, created_at) VALUES (?, ?, NULL, ?, ?, ?, 42, 1, ?, 'text/markdown', ?, 'worker', 'system', 'svc-old', ?)`
	if _, err := wdb.ExecContext(ctx, insertOld, "art-old-1", "task-1", projectUID, "report.md", "legacy/old/report.md", sha, oldRef, now); err != nil {
		t.Fatalf("insert old row 1: %v", err)
	}
	if _, err := wdb.ExecContext(ctx, insertOld, "art-old-2", "task-2", nil, "notes.txt", "legacy/old/notes.txt", sha, oldRef, now); err != nil {
		t.Fatalf("insert old row 2: %v", err)
	}

	// Apply the R3 upgrade.
	applyWorkSQL(t, ctx, wdb, "0065-artifact-registry-scope.sql")

	// Existing rows keep content_ref_json and are backfilled.
	for _, tc := range []struct {
		id, taskID, scopeID string
	}{
		{"art-old-1", "task-1", "task-1"},
		{"art-old-2", "task-2", "task-2"},
	} {
		var scopeKind, scopeID, taskID, kind, state string
		var declared bool
		var raw []byte
		if err := wdb.QueryRowContext(ctx, "SELECT scope_kind, COALESCE(scope_id,''), COALESCE(task_id,''), kind, state, declared_flag, content_ref_json FROM task_artifacts WHERE artifact_id = ?", tc.id).
			Scan(&scopeKind, &scopeID, &taskID, &kind, &state, &declared, &raw); err != nil {
			t.Fatalf("read upgraded %s: %v", tc.id, err)
		}
		if scopeKind != "task" || scopeID != tc.scopeID || taskID != tc.taskID {
			t.Fatalf("%s scope after upgrade = %q/%q/%q, want task/%q/%q", tc.id, scopeKind, scopeID, taskID, tc.scopeID, tc.taskID)
		}
		if kind != "file" || state != "active" || declared {
			t.Fatalf("%s defaults after upgrade = kind=%q state=%q declared=%v, want file/active/false", tc.id, kind, state, declared)
		}
		var ref map[string]any
		if err := json.Unmarshal(raw, &ref); err != nil || ref["object_key"] != "legacy/old/report.md" {
			t.Fatalf("%s content_ref_json lost: %s (err %v)", tc.id, raw, err)
		}
	}

	// task_id is nullable now: a project-scope row stores task_id NULL.
	projRef := `{"kind":"object","object_key":"projects/` + projectUID + `/result.md","sha256":"` + sha + `","size":42}`
	projProv := `{"legacy_key":"projects/` + projectUID + `/result.md","import_batch":"r3-test"}`
	insertProject := `INSERT INTO task_artifacts (artifact_id, task_id, team_uid, project_uid, name, object_key, provider, bucket, version_id, etag, snapshot_id, size, version, sha256, content_type, content_ref_json, source, registered_by_type, registered_by_id, created_at, scope_kind, scope_id, kind, state, provenance_json, declared_flag) VALUES (?, NULL, NULL, ?, ?, ?, 'minio', 'b', '', '', '', 42, 1, ?, 'text/markdown', ?, 'legacy', 'system', 'svc-migrate', ?, 'project', ?, 'report', 'historical', ?, 1)`
	if _, err := wdb.ExecContext(ctx, insertProject, "art-proj-1", projectUID, "result.md", "projects/"+projectUID+"/result.md", sha, projRef, now, projectUID, projProv); err != nil {
		t.Fatalf("insert project-scope row: %v", err)
	}
	var taskID sql.NullString
	var scopeKind, scopeID, kind, state, source string
	var declared bool
	var prov []byte
	if err := wdb.QueryRowContext(ctx, "SELECT task_id, scope_kind, COALESCE(scope_id,''), kind, state, declared_flag, source, provenance_json FROM task_artifacts WHERE artifact_id = 'art-proj-1'").
		Scan(&taskID, &scopeKind, &scopeID, &kind, &state, &declared, &source, &prov); err != nil {
		t.Fatalf("read project-scope row: %v", err)
	}
	if taskID.Valid {
		t.Fatalf("project-scope task_id = %q, want NULL", taskID.String)
	}
	if scopeKind != "project" || scopeID != projectUID || kind != "report" || state != "historical" || !declared || source != "legacy" {
		t.Fatalf("project-scope row = %q/%q/%q/%q/%v/%q", scopeKind, scopeID, kind, state, declared, source)
	}
	var provMap map[string]any
	if err := json.Unmarshal(prov, &provMap); err != nil || provMap["import_batch"] != "r3-test" {
		t.Fatalf("provenance_json lost: %s (err %v)", prov, err)
	}

	// An old-shaped insert (no registry columns) still gets the column
	// defaults. scope_id is intentionally not asserted here: a raw INSERT
	// bypasses the service writer, which is what fills scope_id=task_id;
	// the upgrade backfill above covers pre-existing rows.
	insertNewOld := `INSERT INTO task_artifacts (artifact_id, task_id, team_uid, project_uid, name, object_key, size, version, sha256, content_type, content_ref_json, source, registered_by_type, registered_by_id, created_at) VALUES (?, ?, NULL, NULL, ?, ?, 42, 1, ?, 'text/plain', NULL, 'worker', 'system', 'svc-new', ?)`
	if _, err := wdb.ExecContext(ctx, insertNewOld, "art-new-old", "task-3", "notes.txt", "legacy/new/notes.txt", sha, now); err != nil {
		t.Fatalf("insert old-shaped row after upgrade: %v", err)
	}
	var defScope, defKind, defState string
	var defDeclared bool
	if err := wdb.QueryRowContext(ctx, "SELECT scope_kind, kind, state, declared_flag FROM task_artifacts WHERE artifact_id = 'art-new-old'").
		Scan(&defScope, &defKind, &defState, &defDeclared); err != nil {
		t.Fatalf("read old-shaped row after upgrade: %v", err)
	}
	if defScope != "task" || defKind != "file" || defState != "active" || defDeclared {
		t.Fatalf("old-shaped insert defaults = %q/%q/%q/%v, want task/file/active/false", defScope, defKind, defState, defDeclared)
	}
}
