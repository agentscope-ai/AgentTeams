// live_integration_test.go exercises the indexer against a real
// MySQL/seekdb instance. It is skipped unless the test DSN env vars are
// set; CI runs it without them. Two modes:
//
//	AGENTTEAMS_TEST_OPS_DSN                 → real DB, fake object
//	store (no network needed beyond the DB);
//	AGENTTEAMS_TEST_KB_S3_ENDPOINT + _ACCESS_KEY +
//	AGENTTEAMS_TEST_KB_AGENTS=a,b,c               → real DB + real S3/RustFS
//	reindex of the named agent scopes (the d41 acceptance path).
//
// Both modes register a throwaway anchor / agent prefix and clean up
// exactly the rows they created.
package knowledge

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

func openLivePlatformDB(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	names, err := migrations.SQLFiles(migrations.OpsSQL, "ops")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if migrations.Version(n) < "0030" {
			continue
		}
		raw, err := migrations.SQL(migrations.OpsSQL, "ops", n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, string(raw)); err != nil {
			t.Fatalf("apply %s: %v", n, err)
		}
	}
	return db
}

// TestLiveReindexIntegration rebuilds one agent projection on a real
// database using an in-memory object store, then verifies the rows and
// the Scopes listing.
func TestLiveReindexIntegration(t *testing.T) {
	dsn := os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if dsn == "" {
		t.Skip("AGENTTEAMS_TEST_OPS_DSN not set")
	}
	db := openLivePlatformDB(t, dsn)
	ctx := context.Background()
	stamp := time.Now().UTC().Format("20060102150405.000000")
	owner := "kbtest-" + stamp
	ts := time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC)
	_, err := db.ExecContext(ctx,
		`INSERT INTO pc_anchors (anchor_type, anchor_id, pc_scope_id, backend_kind, created_at, updated_at)
		 VALUES ('agent', ?, ?, 'powercontext', NOW(6), NOW(6))`,
		owner, "pc-scope-"+owner)
	if err != nil {
		t.Fatalf("insert anchor: %v", err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		db.ExecContext(cctx, "DELETE FROM knowledge_nodes WHERE anchor_id=?", owner)
		db.ExecContext(cctx, "DELETE FROM knowledge_edges WHERE anchor_id=?", owner)
		db.ExecContext(cctx, "DELETE FROM pc_anchors WHERE anchor_id=?", owner)
	})

	dayBody := "# 2026-01-15 daily log\n\n- did the thing\n"
	digestBody := "# Deploy procedure\n\n1. build\n2. ship\n"
	ix := &Indexer{
		DB: db,
		Objects: &fakeObjectStore{
			objects: []S3Object{
				{Key: "agents/" + owner + "/memory/2026-01-15.md", Size: int64(len(dayBody)), LastModified: ts},
				{Key: "agents/" + owner + "/digest/procedure/deploy.md", Size: int64(len(digestBody)), LastModified: ts},
				{Key: "agents/" + owner + "/memory/2026-01-15/deep-dive.md", Size: int64(len(dayBody)), LastModified: ts},
				{Key: "agents/" + owner + "/state/cache.db", Size: 16, LastModified: ts},
				{Key: "agents/" + owner + "/plugins/notes.md", Size: 16, LastModified: ts},
			},
			bodies: map[string]string{
				"agents/" + owner + "/memory/2026-01-15.md":           dayBody,
				"agents/" + owner + "/digest/procedure/deploy.md":     digestBody,
				"agents/" + owner + "/memory/2026-01-15/deep-dive.md": dayBody,
			},
		},
		Bucket: "bkt",
		Log:    testLog(),
		Now:    func() time.Time { return testNow },
	}
	res, err := ix.Reindex(ctx, "agent:"+owner)
	if err != nil {
		t.Fatalf("reindex: %v", err)
	}
	if res.Nodes != 3 || !res.Changed {
		t.Fatalf("reindex result = %+v, want 3 nodes (daily x2 + digest), cache.db and plugins excluded", res)
	}

	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=?", "agent", owner).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("knowledge_nodes rows = %d, want 3", n)
	}

	var kind, nodePath string
	if err := db.QueryRowContext(ctx,
		"SELECT kind, path FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=? AND path LIKE 'digest/%'",
		"agent", owner).Scan(&kind, &nodePath); err != nil {
		t.Fatal(err)
	}
	if kind != "digest" || nodePath != "digest/procedure/deploy.md" {
		t.Fatalf("digest row = %s %s", kind, nodePath)
	}

	src := NewDBSource(db, ix, testLog())
	scopes, err := src.Scopes(ctx)
	if err != nil {
		t.Fatalf("scopes: %v", err)
	}
	seen := false
	for _, s := range scopes {
		if s.ID == "agent:"+owner {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("Scopes() does not list agent:%s (registered anchor): %+v", owner, scopes)
	}
}

// TestLiveReindexAgainstRustFS runs the d41 acceptance path: reindex the
// named agent scopes from the live object store into the live ops schema
// and report the node counts. Skipped unless all three env vars are set.
func TestLiveReindexAgainstRustFS(t *testing.T) {
	dsn := os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	endpoint := os.Getenv("AGENTTEAMS_TEST_KB_S3_ENDPOINT")
	agents := os.Getenv("AGENTTEAMS_TEST_KB_AGENTS")
	if dsn == "" || endpoint == "" || agents == "" {
		t.Skip("AGENTTEAMS_TEST_OPS_DSN / AGENTTEAMS_TEST_KB_S3_ENDPOINT / AGENTTEAMS_TEST_KB_AGENTS not all set")
	}
	db := openLivePlatformDB(t, dsn)
	ctx := context.Background()
	store, err := NewS3Store(S3Config{
		Endpoint:  endpoint,
		AccessKey: os.Getenv("AGENTTEAMS_TEST_KB_S3_ACCESS_KEY"),
		SecretKey: os.Getenv("AGENTTEAMS_TEST_KB_S3_SECRET_KEY"),
		Bucket:    envOr("AGENTTEAMS_TEST_KB_S3_BUCKET", "agentteams-storage"),
		Region:    envOr("AGENTTEAMS_TEST_KB_S3_REGION", "us-east-1"),
	})
	if err != nil {
		t.Fatalf("s3 store: %v", err)
	}
	ix := &Indexer{
		DB:            db,
		Objects:       store,
		Bucket:        envOr("AGENTTEAMS_TEST_KB_S3_BUCKET", "agentteams-storage"),
		StoragePrefix: os.Getenv("AGENTTEAMS_TEST_KB_STORAGE_PREFIX"),
		Log:           testLog(),
		Now:           func() time.Time { return time.Now().UTC() },
	}
	owners := []string{}
	for _, owner := range strings.Split(agents, ",") {
		owner = strings.TrimSpace(owner)
		if owner != "" {
			owners = append(owners, owner)
		}
	}
	total := 0
	for _, owner := range owners {
		res, err := ix.Reindex(ctx, "agent:"+owner)
		if err != nil {
			t.Errorf("reindex agent:%s: %v", owner, err)
			continue
		}
		total += res.Nodes
		t.Logf("agent:%s indexed %d nodes (%d edges) changed=%v version=%s", owner, res.Nodes, res.Edges, res.Changed, res.Version)
	}
	t.Logf("TOTAL indexed nodes across %d agents: %d", len(owners), total)
	if total == 0 {
		t.Fatal("live reindex produced zero nodes - acceptance criterion not met")
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
