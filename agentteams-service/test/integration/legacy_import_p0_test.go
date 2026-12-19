//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// TestLegacyImportRequesterAttributionAndACLBackfill pins the 13/28 §4.1 /
// ACL §8.4 bridge: a requester resolved to a projected Human is persisted as
// owner_type/owner_id (owner_id = 26-char human_uid), created_by comes from
// the legacy source, and project-acl-migrate can turn it into an owner row.
// Non-human/missing requesters keep needs_owner and never get an owner.
func TestLegacyImportRequesterAttributionAndACLBackfill(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	humanUID := task.NewID()
	humanName := "legacy-human-" + suffix
	agentName := "legacy-agent-" + suffix
	now := s.Now()
	if _, err := s.Res.ExecContext(ctx,
		"INSERT INTO humans (human_uid, username, human_json, updated_at) VALUES (?, ?, '{}', ?)",
		humanUID, humanName, now); err != nil {
		t.Fatalf("seed human: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.Res.ExecContext(context.Background(), "DELETE FROM humans WHERE human_uid = ?", humanUID)
	})
	if _, err := s.Res.ExecContext(ctx,
		"INSERT INTO workers (name, worker_name, spec_hash, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
		agentName, agentName, strings.Repeat("a", 64), now, now); err != nil {
		t.Fatalf("seed worker: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.Res.ExecContext(context.Background(), "DELETE FROM workers WHERE name = ?", agentName)
	})

	var batches []string
	importOne := func(key string, meta map[string]any) string {
		t.Helper()
		uid := task.NewID()
		rep, err := s.ImportLegacyProject(ctx, task.LegacyImportRequest{
			Source: "legacy-meta", Scope: "global", Path: "shared/projects/" + key + "/meta.json",
			DirName: key, ProjectUID: uid, Meta: meta,
		}, task.Actor{Type: "system", ID: "importer"})
		if err != nil {
			t.Fatalf("import %s: %v", key, err)
		}
		batches = append(batches, rep.BatchID)
		return rep.BatchID
	}
	t.Cleanup(func() {
		for _, id := range batches {
			_ = s.RollbackImportBatch(context.Background(), id, task.Actor{Type: "system", ID: "importer"})
		}
	})

	rawProjectRoom := "room:!p0-project-" + suffix + ":matrix.local"
	rawTaskRoom := "matrix:!p0-task-" + suffix + ":matrix.local"
	humanKey := "p0-human-" + suffix
	humanMeta := map[string]any{
		"project_id":      humanKey,
		"title":           "P0 Human",
		"status":          "active",
		"requester":       "@" + humanName + ":matrix.local",
		"source":          "Manager",
		"project_room_id": rawProjectRoom,
		"tasks": []any{
			map[string]any{"task_id": "p0-task-" + suffix, "title": "T", "status": "pending", "room_id": rawTaskRoom},
		},
	}
	humanBatch := importOne(humanKey, humanMeta)
	humanProject := projectUIDByKey(t, s, humanKey)
	if humanBatch == "" {
		t.Fatal("missing batch id")
	}

	var ownerType, ownerID, createdByType, createdByID, metadataRaw string
	if err := s.DB.QueryRowContext(ctx,
		"SELECT COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(created_by_type,''), COALESCE(created_by_id,''), COALESCE(metadata_json,'{}') FROM projects WHERE project_uid = ?",
		humanProject).Scan(&ownerType, &ownerID, &createdByType, &createdByID, &metadataRaw); err != nil {
		t.Fatalf("read imported project: %v", err)
	}
	if ownerType != "human" || ownerID != humanUID {
		t.Fatalf("owner attribution = %q/%q, want human/%q", ownerType, ownerID, humanUID)
	}
	if createdByType != "agent" || createdByID != "manager" {
		t.Fatalf("created_by attribution = %q/%q, want agent/manager", createdByType, createdByID)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataRaw), &metadata); err != nil {
		t.Fatalf("metadata json: %v", err)
	}
	if metadata["legacy_requester"] != humanMeta["requester"] {
		t.Fatalf("metadata legacy_requester = %v, want %v", metadata["legacy_requester"], humanMeta["requester"])
	}
	if metadata["project_room_id"] != "!p0-project-"+suffix+":matrix.local" {
		t.Fatalf("metadata project_room_id = %v", metadata["project_room_id"])
	}
	if metadata["legacy_project_room_id"] != rawProjectRoom {
		t.Fatalf("metadata legacy_project_room_id = %v", metadata["legacy_project_room_id"])
	}
	var taskOriginRoom string
	if err := s.DB.QueryRowContext(ctx, "SELECT COALESCE(origin_room_id,'') FROM tasks WHERE id = ?", "p0-task-"+suffix).Scan(&taskOriginRoom); err != nil {
		t.Fatalf("read imported task: %v", err)
	}
	if taskOriginRoom != "!p0-task-"+suffix+":matrix.local" {
		t.Fatalf("task origin_room_id = %q", taskOriginRoom)
	}
	var roomBindings int
	if err := s.Res.QueryRowContext(ctx, "SELECT COUNT(*) FROM project_rooms WHERE project_uid = ?", humanProject).Scan(&roomBindings); err != nil {
		t.Fatal(err)
	}
	if roomBindings != 2 {
		t.Fatalf("imported project room bindings = %d, want 2", roomBindings)
	}

	// Agent requester: resolved in res.workers, never promoted to owner.
	agentKey := "p0-agent-" + suffix
	importOne(agentKey, map[string]any{
		"project_id": agentKey, "title": "P0 Agent", "status": "active",
		"requester": "@" + agentName + ":matrix.local", "source": "matrix",
	})
	agentProject := projectUIDByKey(t, s, agentKey)
	if err := s.DB.QueryRowContext(ctx,
		"SELECT COALESCE(owner_type,''), COALESCE(owner_id,'') FROM projects WHERE project_uid = ?", agentProject).
		Scan(&ownerType, &ownerID); err != nil {
		t.Fatal(err)
	}
	if ownerType != "agent" || ownerID != agentName {
		t.Fatalf("agent requester attribution = %q/%q, want agent/%q", ownerType, ownerID, agentName)
	}

	// Missing requester and an unresolvable bare name remain needs_owner.
	missingKey := "p0-missing-" + suffix
	importOne(missingKey, map[string]any{"project_id": missingKey, "title": "P0 Missing", "status": "active"})
	unknownKey := "p0-unknown-" + suffix
	unknownName := "ghost-" + suffix
	importOne(unknownKey, map[string]any{
		"project_id": unknownKey, "title": "P0 Unknown", "status": "active", "requester": unknownName,
	})
	missingProject := projectUIDByKey(t, s, missingKey)
	unknownProject := projectUIDByKey(t, s, unknownKey)
	if err := s.DB.QueryRowContext(ctx,
		"SELECT COALESCE(owner_type,''), COALESCE(owner_id,'') FROM projects WHERE project_uid = ?", unknownProject).
		Scan(&ownerType, &ownerID); err != nil {
		t.Fatal(err)
	}
	if ownerType != "unknown" || ownerID != unknownName {
		t.Fatalf("unknown requester attribution = %q/%q, want unknown/%q", ownerType, ownerID, unknownName)
	}
	if err := s.DB.QueryRowContext(ctx,
		"SELECT COALESCE(owner_type,''), COALESCE(owner_id,'') FROM projects WHERE project_uid = ?", missingProject).
		Scan(&ownerType, &ownerID); err != nil {
		t.Fatal(err)
	}
	if ownerType != "" || ownerID != "" {
		t.Fatalf("missing requester attribution = %q/%q, want empty", ownerType, ownerID)
	}

	// project-acl-migrate's engine turns the Human requester into an owner and
	// marks the three non-human/missing projects needs_owner.
	rep, err := s.BackfillLegacyProjectACL(ctx, true)
	if err != nil {
		t.Fatalf("acl backfill: %v", err)
	}
	if rep.OwnerInserted != 1 || rep.NeedsOwner != 3 {
		t.Fatalf("acl report owner_inserted=%d needs_owner=%d actions=%+v", rep.OwnerInserted, rep.NeedsOwner, rep.Actions)
	}
	var role string
	if err := s.DB.QueryRowContext(ctx,
		"SELECT role FROM project_members WHERE project_uid = ? AND principal_uid = ?", humanProject, humanUID).
		Scan(&role); err != nil {
		t.Fatalf("backfilled owner: %v", err)
	}
	if role != "owner" {
		t.Fatalf("backfilled owner role = %q", role)
	}
	for _, uid := range []string{agentProject, missingProject, unknownProject} {
		var owners, markers int
		if err := s.DB.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM project_members WHERE project_uid = ? AND role = 'owner'", uid).Scan(&owners); err != nil {
			t.Fatal(err)
		}
		if err := s.DB.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM project_acl_audit WHERE project_uid = ? AND action = 'acl.backfill.needs_owner'", uid).Scan(&markers); err != nil {
			t.Fatal(err)
		}
		if owners != 0 || markers != 1 {
			t.Fatalf("project %s owners=%d needs_owner markers=%d", uid, owners, markers)
		}
	}
}

// TestLegacyImportHTTPRequesterMapping pins the same attribution through the
// admin HTTP handler (POST /api/v1/imports/legacy), not just the offline
// Store call.
func TestLegacyImportHTTPRequesterMapping(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	humanUID := task.NewID()
	humanName := "legacy-http-human-" + suffix
	now := s.Now()
	if _, err := s.Res.ExecContext(ctx,
		"INSERT INTO humans (human_uid, username, human_json, updated_at) VALUES (?, ?, '{}', ?)",
		humanUID, humanName, now); err != nil {
		t.Fatalf("seed human: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.Res.ExecContext(context.Background(), "DELETE FROM humans WHERE human_uid = ?", humanUID)
	})
	key := "p0-http-" + suffix
	meta := map[string]any{
		"project_id": key, "title": "P0 HTTP", "status": "active",
		"requester": "@" + humanName + ":matrix.local", "source": "Manager",
	}
	bodyMeta, _ := json.Marshal(meta)
	body := fmt.Sprintf(`{"path":"shared/projects/%s/meta.json","dir_name":%q,"project_uid":%q,"meta":%s}`,
		key, key, task.NewID(), bodyMeta)
	code, resp := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/imports/legacy", body, nil)
	if code != http.StatusOK {
		t.Fatalf("http import = %d %v", code, resp)
	}
	batch, _ := resp["batch_id"].(string)
	if batch != "" {
		t.Cleanup(func() {
			_ = s.RollbackImportBatch(context.Background(), batch, task.Actor{Type: "system", ID: "importer"})
		})
	}
	project := projectUIDByKey(t, s, key)
	var ownerType, ownerID, metadataRaw string
	if err := s.DB.QueryRowContext(ctx,
		"SELECT COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(metadata_json,'{}') FROM projects WHERE project_uid = ?", project).
		Scan(&ownerType, &ownerID, &metadataRaw); err != nil {
		t.Fatalf("read http imported project: %v", err)
	}
	if ownerType != "human" || ownerID != humanUID {
		t.Fatalf("http owner attribution = %q/%q, want human/%q", ownerType, ownerID, humanUID)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataRaw), &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata["legacy_requester"] != meta["requester"] {
		t.Fatalf("http metadata legacy_requester = %v", metadata["legacy_requester"])
	}
}

func projectUIDByKey(t *testing.T, s *task.Store, key string) string {
	t.Helper()
	var uid string
	if err := s.DB.QueryRowContext(context.Background(), "SELECT project_uid FROM projects WHERE project_key = ?", key).Scan(&uid); err != nil {
		t.Fatalf("project %q: %v", key, err)
	}
	return uid
}
