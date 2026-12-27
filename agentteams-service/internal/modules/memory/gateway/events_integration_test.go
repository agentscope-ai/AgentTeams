package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/anchors"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/meta"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

// TestOutboxIntegration is the real-DB outbox end-to-end gate (skipped without
// AGENTTEAMS_TEST_OPS_DSN): gateway write -> memory_outbox row -> GET events
// cursor replay, against the live ops schema (platform metadata).
func TestOutboxIntegration(t *testing.T) {
	dsn := os.Getenv("AGENTTEAMS_TEST_OPS_DSN")
	if dsn == "" {
		t.Skip("AGENTTEAMS_TEST_OPS_DSN not set")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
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
	stamp := time.Now().Format("150405.000000")
	anchorID := "w3-itest-" + stamp
	registry := &anchors.Store{DB: db}
	if _, err := registry.Upsert(ctx, anchors.Anchor{
		Type: anchors.Agent, ID: anchorID, PCScopeID: "scp_w3_" + stamp, BackendKind: "powercontext",
	}); err != nil {
		t.Fatalf("register anchor: %v", err)
	}
	pc := newFakePC()
	pcsrv := httptest.NewServer(pc)
	defer pcsrv.Close()
	backend := NewPCProxyBackend(PCProxyConfig{
		BaseURL: pcsrv.URL + "/internal/v1/mem", Token: testBearer, Scopes: registry,
		Now: func() time.Time { return testNow },
	})
	gw, err := New(Config{
		Backend: backend, Registry: registry, Meta: NewOutboxStore(meta.NewMySQL(db)),
		BearerToken: testBearer, ClaimsSecret: testSecret, Now: func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mux := http.NewServeMux()
	gw.Mount(testMounter{mux})
	call := func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testBearer)
		setActorHeaders(req, managerActor())
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	createRec := call(http.MethodPost, Prefix+"/anchors/agent:"+anchorID+"/entries", `{"content_type":"fact","text":"live"}`, nil)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create = %d (%s)", createRec.Code, createRec.Body.String())
	}
	var entry memory.Entry
	if err := json.Unmarshal(createRec.Body.Bytes(), &entry); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.ExecContext(context.Background(), "DELETE FROM memory_outbox WHERE aggregate_id=?", entry.ID)
		// The anchor registration above emits one memory.anchor.upserted
		// outbox row (aggregate_id = "agent:<id>"); clean it with the row.
		db.ExecContext(context.Background(), "DELETE FROM memory_outbox WHERE aggregate_id=?", "agent:"+anchorID)
		db.ExecContext(context.Background(), "DELETE FROM pc_anchors WHERE anchor_id=?", anchorID)
	})
	replaceRec := call(http.MethodPut, Prefix+"/anchors/agent:"+anchorID+"/entries/"+entry.ID, `{"text":"live2"}`, map[string]string{"If-Match": memory.ETagForRevision(1)})
	if replaceRec.Code != http.StatusOK {
		t.Fatalf("replace = %d (%s)", replaceRec.Code, replaceRec.Body.String())
	}
	rec := httptest.NewRecorder()
	(&EventsHandler{DB: db}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/modules/memory/events?after_seq=0&limit=50", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("events = %d (%s)", rec.Code, rec.Body.String())
	}
	var resp EventsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	var seen []OutboxEventView
	for _, e := range resp.Events {
		if e.AggregateID == entry.ID {
			seen = append(seen, e)
		}
	}
	if len(seen) != 2 || seen[0].EventType != EventEntryCreated || seen[1].EventType != EventEntryUpdated || seen[0].Seq >= seen[1].Seq {
		t.Fatalf("outbox replay = %+v", seen)
	}
	if resp.NextAfterSeq < seen[1].Seq {
		t.Fatalf("next_after_seq = %d, last event seq = %d", resp.NextAfterSeq, seen[1].Seq)
	}
}
