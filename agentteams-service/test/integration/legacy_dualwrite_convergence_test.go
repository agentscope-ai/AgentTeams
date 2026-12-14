//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// TestLegacyDualWriteConvergence is the acceptance test for the legacy
// importer F-A~F-D fixes (task/v1 designV10 + the 20261118 finding):
// dual-write images (the same project key appearing in several legacy files)
// must
//   - not block the import: the second writer records a kept_live conflict
//     in import_conflicts instead of hard-failing with 1062 (F-B), and
//   - converge on exactly one projects row per ownership tuple, with the
//     alias, the workflow instance, and the tasks all pointing at that
//     row's uid (F-D). The ownership tuple itself is derived by the single
//     shared source legacyOwnerScope (F-A), and camelCase projectId metas
//     resolve their key via projectId (F-C).
func TestLegacyDualWriteConvergence(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	actor := task.Actor{Type: "system", ID: "importer"}

	root := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Pair A: global dual-write pair (no team field on either side, so both
	// derive the global tuple) plus a third task-only writer that spells
	// the link camelCase (F-C). Task-only metas import the project shell
	// and no task rows — existing corpus semantics.
	write("shared/projects/dup-1/meta.json",
		"{\"project_id\":\"dup-1\",\"title\":\"Dual Write 1\",\"status\":\"active\",\"tasks\":[{\"task_id\":\"dup-1-01\",\"title\":\"T1\",\"status\":\"pending\",\"depends_on\":[]}]}")
	write("teams/biz-team/shared/projects/dup-1/meta.json",
		"{\"project_id\":\"dup-1\",\"title\":\"Dual Write 1 (team copy)\",\"status\":\"active\"}")
	write("shared/tasks/dup-1-02/meta.json",
		"{\"task_id\":\"dup-1-02\",\"projectId\":\"dup-1\",\"title\":\"T2\",\"status\":\"in_progress\"}")
	// Pair B: scope-divergent pair — a team field on one copy derives the
	// team tuple while the other stays global: two different ownership
	// tuples, therefore two rows and no V10 conflict.
	write("teams/ops-team/shared/projects/team-div/meta.json",
		"{\"project_id\":\"team-div\",\"title\":\"Team Divergent\",\"team_id\":\"ops-team\"}")
	write("shared/projects/team-div/meta.json",
		"{\"project_id\":\"team-div\",\"title\":\"Team Divergent (global copy)\"}")

	importMeta := func(rel string) (string, *task.LegacyImportReport) {
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		var meta map[string]any
		if err := json.Unmarshal(raw, &meta); err != nil {
			t.Fatal(err)
		}
		uid := task.NewID()
		rep, err := s.ImportLegacyProject(ctx, task.LegacyImportRequest{Source: "unit-mini", Path: rel, ProjectUID: uid, Meta: meta}, actor)
		if err != nil {
			t.Fatalf("import %s: %v", rel, err)
		}
		return uid, rep
	}

	uidA1, _ := importMeta("shared/projects/dup-1/meta.json")
	uidA2, repA2 := importMeta("teams/biz-team/shared/projects/dup-1/meta.json")
	uidA3, repA3 := importMeta("shared/tasks/dup-1-02/meta.json")
	uidB1, repB1 := importMeta("teams/ops-team/shared/projects/team-div/meta.json")
	uidB2, repB2 := importMeta("shared/projects/team-div/meta.json")
	_ = uidA2
	_ = uidA3

	// V10: the second and third writers are not blocked; each records
	// exactly one kept_live project conflict for its own batch.
	if repA2.Conflicts != 1 {
		t.Fatalf("second writer conflicts = %d, want 1 (kept_live project conflict)", repA2.Conflicts)
	}
	if repA3.Conflicts != 1 {
		t.Fatalf("third writer conflicts = %d, want 1", repA3.Conflicts)
	}
	// Scope-divergent pair: different ownership tuples → no conflict.
	if repB1.Conflicts != 0 || repB2.Conflicts != 0 {
		t.Fatalf("scope-divergent conflicts = %d/%d, want 0/0 (different tuples)", repB1.Conflicts, repB2.Conflicts)
	}

	// F-D: exactly one projects row for the global dup-1 tuple.
	var n int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM projects WHERE project_key = 'dup-1'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("dup-1 project rows = %d, want exactly 1", n)
	}
	var liveUID, scope, team string
	if err := s.DB.QueryRowContext(ctx, "SELECT project_uid, owner_scope, COALESCE(owner_team_id, '') FROM projects WHERE project_key = 'dup-1'").Scan(&liveUID, &scope, &team); err != nil {
		t.Fatal(err)
	}
	if scope != "global" || team != "" {
		t.Fatalf("dup-1 ownership = (%q,%q), want (global, empty)", scope, team)
	}
	// kept_live: the row belongs to the first writer, not a later one.
	if liveUID != uidA1 {
		t.Fatalf("dup-1 row uid = %s, want first writer %s (kept_live)", liveUID, uidA1)
	}
	// The conflict row is deduped to one row per key and records the live
	// uid with kept_live resolution.
	var cn int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM import_conflicts WHERE entity_type = 'project' AND entity_id = 'dup-1' AND field = 'project_uid'").Scan(&cn); err != nil {
		t.Fatal(err)
	}
	if cn != 1 {
		t.Fatalf("dup-1 conflict rows = %d, want 1 (deduped by entity+field)", cn)
	}
	var resolution, liveVal string
	if err := s.DB.QueryRowContext(ctx, "SELECT resolution, live_value FROM import_conflicts WHERE entity_type = 'project' AND entity_id = 'dup-1' AND field = 'project_uid'").Scan(&resolution, &liveVal); err != nil {
		t.Fatal(err)
	}
	if resolution != "kept_live" || liveVal != uidA1 {
		t.Fatalf("conflict row = %s/%s, want kept_live/%s", resolution, liveVal, uidA1)
	}

	// Alias targets must exist in projects (the dangling-alias bug is gone).
	for _, key := range []string{"dup-1", "team-div"} {
		var target string
		if err := s.DB.QueryRowContext(ctx, "SELECT project_uid FROM project_aliases WHERE alias_key = ?", key).Scan(&target); err != nil {
			t.Fatalf("alias %s: %v", key, err)
		}
		var exist int
		if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM projects WHERE project_uid = ?", target).Scan(&exist); err != nil {
			t.Fatal(err)
		}
		if exist != 1 {
			t.Fatalf("alias %s target %s missing from projects", key, target)
		}
	}

	// Workflow instances converge on the row's uid and nothing dangles.
	var inst int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflow_instances WHERE project_uid = ?", liveUID).Scan(&inst); err != nil {
		t.Fatal(err)
	}
	if inst != 1 {
		t.Fatalf("dup-1 workflow instances = %d, want 1", inst)
	}
	var dangling int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflow_instances i LEFT JOIN projects p ON p.project_uid = i.project_uid WHERE p.project_uid IS NULL").Scan(&dangling); err != nil {
		t.Fatal(err)
	}
	if dangling != 0 {
		t.Fatalf("dangling workflow instances = %d", dangling)
	}

	// The first writer's task lives under the converged uid, once.
	var t1 int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE id = 'dup-1-01' AND project_uid = ?", liveUID).Scan(&t1); err != nil {
		t.Fatal(err)
	}
	if t1 != 1 {
		t.Fatalf("dup-1-01 rows under the live uid = %d, want 1", t1)
	}

	// Pair B: one row per ownership tuple (the F-A scope semantics).
	var bn int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM projects WHERE project_key = 'team-div'").Scan(&bn); err != nil {
		t.Fatal(err)
	}
	if bn != 2 {
		t.Fatalf("team-div rows = %d, want 2 (one per ownership tuple)", bn)
	}
	for _, want := range []string{uidB1, uidB2} {
		var ok int
		if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM projects WHERE project_uid = ?", want).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		if ok != 1 {
			t.Fatalf("team-div row for %s missing", want)
		}
	}
}
