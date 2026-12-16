package meta

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
)

func testStore(t *testing.T) (*MySQL, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return &MySQL{DB: db}, mock
}

func fixedTime() time.Time { return time.Unix(1700000000, 0).UTC() }

func TestEnqueueEvent(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_outbox")).
		WithArgs("entry", "e1", "team", "t1", "memory.entry.created", `{"k":1}`, now).
		WillReturnResult(sqlmock.NewResult(7, 1))
	seq, err := store.EnqueueEvent(context.Background(), Event{
		AggregateType: "entry", AggregateID: "e1",
		Anchor:    memory.Anchor{Kind: memory.KindTeam, ID: "t1"},
		EventType: "memory.entry.created", Payload: `{"k":1}`, CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if seq != 7 {
		t.Fatalf("seq = %d, want 7", seq)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestEnqueueEventInvalidAnchor(t *testing.T) {
	store, _ := testStore(t)
	_, err := store.EnqueueEvent(context.Background(), Event{AggregateType: "entry"})
	if !errors.Is(err, memory.ErrInvalidAnchor) {
		t.Fatalf("err = %v, want ErrInvalidAnchor", err)
	}
}

func TestTxCommitsOutboxEventInSameTransaction(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_outbox")).
		WithArgs("anchor", "human:h1", "human", "h1", "memory.anchor.created", `{}`, now).
		WillReturnResult(sqlmock.NewResult(11, 1))
	mock.ExpectCommit()
	var got int64
	err := store.Tx(context.Background(), func(h TxHandle) error {
		seq, err := h.EnqueueEvent(context.Background(), Event{
			AggregateType: "anchor", AggregateID: "human:h1",
			Anchor:    memory.Anchor{Kind: memory.KindHuman, ID: "h1"},
			EventType: "memory.anchor.created", Payload: `{}`, CreatedAt: now,
		})
		got = seq
		return err
	})
	if err != nil {
		t.Fatalf("tx: %v", err)
	}
	if got != 11 {
		t.Fatalf("seq = %d, want 11", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTxRollsBackOnHandlerError(t *testing.T) {
	store, mock := testStore(t)
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_outbox")).WillReturnError(errors.New("boom"))
	mock.ExpectRollback()
	callErr := errors.New("handler failed")
	err := store.Tx(context.Background(), func(h TxHandle) error {
		_, perr := h.EnqueueEvent(context.Background(), Event{
			AggregateType: "entry", AggregateID: "e1",
			Anchor:    memory.Anchor{Kind: memory.KindAgent, ID: "a1"},
			EventType: "memory.entry.created", Payload: `{}`, CreatedAt: fixedTime(),
		})
		if perr == nil {
			t.Fatal("expected the enqueue to fail")
		}
		return callErr
	})
	if !errors.Is(err, callErr) {
		t.Fatalf("err = %v, want handler error", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

const eventRowsCols = "seq, aggregate_type, aggregate_id, anchor_type, anchor_id, event_type, payload, created_at, published_at, attempts, last_error"

func TestPendingEvents(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	rows := sqlmock.NewRows([]string{"seq", "aggregate_type", "aggregate_id", "anchor_type", "anchor_id",
		"event_type", "payload", "created_at", "published_at", "attempts", "last_error"}).
		AddRow(int64(1), "entry", "e1", "team", "t1", "memory.entry.created", `{}`, now, nil, 0, nil).
		AddRow(int64(2), "export", "x1", "human", "h1", "memory.export.done", `{}`, now, now, 1, "err")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + eventRowsCols + " FROM memory_outbox WHERE published_at IS NULL ORDER BY seq LIMIT ?")).
		WithArgs(10).
		WillReturnRows(rows)
	events, err := store.PendingEvents(context.Background(), 10)
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("len = %d, want 2", len(events))
	}
	if events[0].Anchor != (memory.Anchor{Kind: memory.KindTeam, ID: "t1"}) || events[0].PublishedAt != nil {
		t.Fatalf("event[0] = %+v", events[0])
	}
	if events[1].PublishedAt == nil || events[1].Attempts != 1 || events[1].LastError != "err" {
		t.Fatalf("event[1] = %+v", events[1])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPendingEventsNoLimit(t *testing.T) {
	store, mock := testStore(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + eventRowsCols + " FROM memory_outbox WHERE published_at IS NULL ORDER BY seq")).
		WillReturnRows(sqlmock.NewRows([]string{"seq", "aggregate_type", "aggregate_id", "anchor_type", "anchor_id",
			"event_type", "payload", "created_at", "published_at", "attempts", "last_error"}))
	events, err := store.PendingEvents(context.Background(), 0)
	if err != nil || len(events) != 0 {
		t.Fatalf("pending = %v, %v", events, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestStorageRefs(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO storage_refs")).
		WithArgs("exports/a.md", "abc", int64(12), "export", "e1", now).
		WillReturnResult(sqlmock.NewResult(1, 1))
	if err := store.UpsertStorageRef(context.Background(), StorageRef{
		ObjectKey: "exports/a.md", SHA256: "abc", SizeBytes: 12, OwnerType: "export", OwnerID: "e1", CreatedAt: now,
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT object_key, sha256, size_bytes, owner_type, owner_id, created_at FROM storage_refs WHERE object_key=? AND owner_type=? AND owner_id=?")).
		WithArgs("exports/a.md", "export", "e1").
		WillReturnRows(sqlmock.NewRows([]string{"object_key", "sha256", "size_bytes", "owner_type", "owner_id", "created_at"}).
			AddRow("exports/a.md", "abc", int64(12), "export", "e1", now))
	ref, err := store.GetStorageRef(context.Background(), "exports/a.md", "export", "e1")
	if err != nil || ref.SizeBytes != 12 || ref.SHA256 != "abc" {
		t.Fatalf("get = %+v, %v", ref, err)
	}
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM storage_refs WHERE object_key=? AND owner_type=? AND owner_id=?")).
		WithArgs("exports/a.md", "export", "e1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := store.DeleteStorageRef(context.Background(), "exports/a.md", "export", "e1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestKnowledgeNodes(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	anchor := memory.Anchor{Kind: memory.KindProject, ID: "p1"}
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO knowledge_nodes")).
		WithArgs("project", "p1", "n1", "memory", "/mem/a.md", "A", int64(2), `{"x":1}`, now).
		WillReturnResult(sqlmock.NewResult(1, 1))
	if err := store.UpsertKnowledgeNode(context.Background(), KnowledgeNode{
		Anchor: anchor, NodeID: "n1", Kind: "memory", Path: "/mem/a.md", Title: "A",
		Version: 2, Meta: `{"x":1}`, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT node_id, kind, path, title, version, meta, updated_at FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=? ORDER BY node_id")).
		WithArgs("project", "p1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "kind", "path", "title", "version", "meta", "updated_at"}).
			AddRow("n1", "memory", "/mem/a.md", "A", int64(2), `{"x":1}`, now).
			AddRow("n2", "source", "/src/b.md", nil, nil, nil, now))
	nodes, err := store.ListKnowledgeNodes(context.Background(), anchor)
	if err != nil || len(nodes) != 2 {
		t.Fatalf("list = %v, %v", nodes, err)
	}
	if nodes[0].Title != "A" || nodes[0].Version != 2 || nodes[1].Title != "" {
		t.Fatalf("nodes = %+v", nodes)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestKnowledgeEdges(t *testing.T) {
	store, mock := testStore(t)
	anchor := memory.Anchor{Kind: memory.KindHuman, ID: "h1"}
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO knowledge_edges")).
		WithArgs("human", "h1", "n1", "n2", "wikilink").
		WillReturnResult(sqlmock.NewResult(1, 1))
	if err := store.UpsertKnowledgeEdge(context.Background(), KnowledgeEdge{Anchor: anchor, SrcID: "n1", DstID: "n2", Kind: "wikilink"}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT src_id, dst_id, kind FROM knowledge_edges WHERE anchor_type=? AND anchor_id=? ORDER BY src_id, dst_id, kind")).
		WithArgs("human", "h1").
		WillReturnRows(sqlmock.NewRows([]string{"src_id", "dst_id", "kind"}).AddRow("n1", "n2", "wikilink"))
	edges, err := store.ListKnowledgeEdges(context.Background(), anchor)
	if err != nil || len(edges) != 1 || edges[0].Kind != "wikilink" {
		t.Fatalf("list = %+v, %v", edges, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestListKnowledgeRejectsInvalidAnchor(t *testing.T) {
	store, _ := testStore(t)
	if _, err := store.ListKnowledgeNodes(context.Background(), memory.Anchor{}); !errors.Is(err, memory.ErrInvalidAnchor) {
		t.Fatalf("nodes err = %v, want ErrInvalidAnchor", err)
	}
	if _, err := store.ListKnowledgeEdges(context.Background(), memory.Anchor{}); !errors.Is(err, memory.ErrInvalidAnchor) {
		t.Fatalf("edges err = %v, want ErrInvalidAnchor", err)
	}
}

// --- memory_idempotency_* ----------------------------------------------

func TestLookupIdempotencyHitAndMiss(t *testing.T) {
	store, mock := testStore(t)
	key := "human:alice\x00w1-key"

	mock.ExpectQuery(regexp.QuoteMeta("SELECT entry_id, payload_hash FROM memory_idempotency WHERE idem_key = ?")).
		WithArgs(key).
		WillReturnRows(sqlmock.NewRows([]string{"entry_id", "payload_hash"}).
			AddRow("art_one", "hash-one"))
	rec, ok, err := store.LookupIdempotency(context.Background(), key)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if !ok || rec.EntryID != "art_one" || rec.PayloadHash != "hash-one" {
		t.Fatalf("record = %+v ok=%v", rec, ok)
	}

	mock.ExpectQuery(regexp.QuoteMeta("SELECT entry_id, payload_hash FROM memory_idempotency WHERE idem_key = ?")).
		WithArgs("human:alice\x00other").
		WillReturnError(sql.ErrNoRows)
	if _, ok, err := store.LookupIdempotency(context.Background(), "human:alice\x00other"); err != nil || ok {
		t.Fatalf("miss: ok=%v err=%v", ok, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRecordIdempotencyInsertAndRace(t *testing.T) {
	store, mock := testStore(t)
	store.Now = func() time.Time { return fixedTime() }
	anchor := memory.Anchor{Kind: memory.KindHuman, ID: "alice"}
	key := anchor.String() + "\x00w1-key"

	// Fresh insert after a SELECT miss.
	mock.ExpectQuery(regexp.QuoteMeta("SELECT payload_hash, entry_id FROM memory_idempotency WHERE idem_key = ?")).
		WithArgs(key).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_idempotency")).
		WithArgs(key, "human", "alice", "art_one", "hash-one", fixedTime()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	if err := store.RecordIdempotency(context.Background(), key, anchor, "art_one", "hash-one"); err != nil {
		t.Fatalf("record: %v", err)
	}

	// Identical existing row: no-op.
	mock.ExpectQuery(regexp.QuoteMeta("SELECT payload_hash, entry_id FROM memory_idempotency WHERE idem_key = ?")).
		WithArgs(key).
		WillReturnRows(sqlmock.NewRows([]string{"payload_hash", "entry_id"}).
			AddRow("hash-one", "art_one"))
	if err := store.RecordIdempotency(context.Background(), key, anchor, "art_one", "hash-one"); err != nil {
		t.Fatalf("no-op re-record: %v", err)
	}

	// Different existing row: the concurrent-create race loser.
	mock.ExpectQuery(regexp.QuoteMeta("SELECT payload_hash, entry_id FROM memory_idempotency WHERE idem_key = ?")).
		WithArgs(key).
		WillReturnRows(sqlmock.NewRows([]string{"payload_hash", "entry_id"}).
			AddRow("hash-other", "art_other"))
	err := store.RecordIdempotency(context.Background(), key, anchor, "art_two", "hash-two")
	if !errors.Is(err, ErrIdempotencyExists) {
		t.Fatalf("err = %v, want ErrIdempotencyExists", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteIdempotency(t *testing.T) {
	store, mock := testStore(t)
	anchor := memory.Anchor{Kind: memory.KindHuman, ID: "alice"}
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM memory_idempotency WHERE anchor_type = ? AND anchor_id = ? AND entry_id = ?")).
		WithArgs("human", "alice", "art_one").
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := store.DeleteIdempotency(context.Background(), anchor, "art_one"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestRecordPromotion pins the memory_promotions INSERT column set against
// the migration-0002 DDL (the schema gate below cross-checks it too).
func TestRecordPromotion(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_promotions")).
		WithArgs("team", "t-1", "contrib-abc", "art_f1", "manager:mgr-1", "verified in review", now).
		WillReturnResult(sqlmock.NewResult(3, 1))
	id, err := store.RecordPromotion(context.Background(), Promotion{
		Anchor:    memory.Anchor{Kind: memory.KindTeam, ID: "t-1"},
		SourceRef: "contrib-abc", EntryRef: "art_f1",
		Actor: "manager:mgr-1", Rationale: "verified in review", CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if id != 3 {
		t.Fatalf("id = %d, want 3", id)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRecordPromotionRejectsMissingSourceRef(t *testing.T) {
	store, _ := testStore(t)
	_, err := store.RecordPromotion(context.Background(), Promotion{
		Anchor: memory.Anchor{Kind: memory.KindTeam, ID: "t-1"},
	})
	if err == nil {
		t.Fatal("expected an error for a promotion without source_ref")
	}
}

func TestPromotionBySource(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id, anchor_type, anchor_id, source_ref, entry_ref, actor, rationale, created_at FROM memory_promotions")).
		WithArgs("team", "t-1", "contrib-abc").
		WillReturnRows(sqlmock.NewRows([]string{"id", "anchor_type", "anchor_id", "source_ref", "entry_ref",
			"actor", "rationale", "created_at"}).
			AddRow(int64(3), "team", "t-1", "contrib-abc", "art_f1", "manager:mgr-1", "ok", now))
	p, ok, err := store.PromotionBySource(context.Background(),
		memory.Anchor{Kind: memory.KindTeam, ID: "t-1"}, "contrib-abc")
	if err != nil || !ok {
		t.Fatalf("got ok=%v err=%v", ok, err)
	}
	if p.ID != 3 || p.EntryRef != "art_f1" ||
		p.Anchor != (memory.Anchor{Kind: memory.KindTeam, ID: "t-1"}) {
		t.Fatalf("promotion = %+v", p)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPromotionBySourceNotFound(t *testing.T) {
	store, mock := testStore(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id, anchor_type, anchor_id, source_ref, entry_ref, actor, rationale, created_at FROM memory_promotions")).
		WithArgs("team", "t-1", "missing").
		WillReturnError(sql.ErrNoRows)
	_, ok, err := store.PromotionBySource(context.Background(),
		memory.Anchor{Kind: memory.KindTeam, ID: "t-1"}, "missing")
	if err != nil || ok {
		t.Fatalf("got ok=%v err=%v, want not-found", ok, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestListPromotions(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id, anchor_type, anchor_id, source_ref, entry_ref, actor, rationale, created_at FROM memory_promotions")).
		WithArgs("team", "t-1", 2).
		WillReturnRows(sqlmock.NewRows([]string{"id", "anchor_type", "anchor_id", "source_ref", "entry_ref",
			"actor", "rationale", "created_at"}).
			AddRow(int64(2), "team", "t-1", "src-b", "art_b", "worker:w-1", "second", now).
			AddRow(int64(1), "team", "t-1", "src-a", "art_a", "manager:mgr-1", "first", now))
	out, err := store.ListPromotions(context.Background(),
		memory.Anchor{Kind: memory.KindTeam, ID: "t-1"}, 2)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(out) != 2 || out[0].ID != 2 || out[1].ID != 1 {
		t.Fatalf("rows = %+v", out)
	}
	if out[0].Anchor != (memory.Anchor{Kind: memory.KindTeam, ID: "t-1"}) {
		t.Fatalf("anchor = %+v", out[0].Anchor)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTxHandleRecordPromotionSameTransaction(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_promotions")).
		WithArgs("team", "t-1", "contrib-abc", "art_f1", "manager:mgr-1", "why", now).
		WillReturnResult(sqlmock.NewResult(5, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_outbox")).
		WithArgs("promotion", "art_f1", "team", "t-1", "memory.promotion.created", `{}`, now).
		WillReturnResult(sqlmock.NewResult(9, 1))
	mock.ExpectCommit()
	var recID, seq int64
	err := store.Tx(context.Background(), func(h TxHandle) error {
		var err error
		recID, err = h.RecordPromotion(context.Background(), Promotion{
			Anchor:    memory.Anchor{Kind: memory.KindTeam, ID: "t-1"},
			SourceRef: "contrib-abc", EntryRef: "art_f1",
			Actor: "manager:mgr-1", Rationale: "why", CreatedAt: now,
		})
		if err != nil {
			return err
		}
		seq, err = h.EnqueueEvent(context.Background(), Event{
			AggregateType: "promotion", AggregateID: "art_f1",
			Anchor:    memory.Anchor{Kind: memory.KindTeam, ID: "t-1"},
			EventType: "memory.promotion.created", Payload: `{}`, CreatedAt: now,
		})
		return err
	})
	if err != nil {
		t.Fatalf("tx: %v", err)
	}
	if recID != 5 || seq != 9 {
		t.Fatalf("ids = %d / %d", recID, seq)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestEventsSinceAllAnchors(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	rows := sqlmock.NewRows([]string{"seq", "aggregate_type", "aggregate_id", "anchor_type", "anchor_id",
		"event_type", "payload", "created_at", "published_at", "attempts", "last_error"}).
		AddRow(int64(3), "entry", "e1", "team", "t1", "memory.entry.created", `{}`, now, nil, 0, nil).
		AddRow(int64(4), "entry", "e2", "human", "h1", "memory.entry.updated", `{}`, now, nil, 0, nil)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT "+eventRowsCols+" FROM memory_outbox WHERE seq > ? ORDER BY seq ASC LIMIT ?")).
		WithArgs(int64(2), 5).
		WillReturnRows(rows)
	events, err := store.EventsSince(context.Background(), 2, 5, nil)
	if err != nil {
		t.Fatalf("events since: %v", err)
	}
	if len(events) != 2 || events[0].Seq != 3 || events[1].Seq != 4 {
		t.Fatalf("rows = %+v", events)
	}
	if events[0].Anchor != (memory.Anchor{Kind: memory.KindTeam, ID: "t1"}) {
		t.Fatalf("anchor = %+v", events[0].Anchor)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestEventsSinceAnchorFilter(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT "+eventRowsCols+
		" FROM memory_outbox WHERE seq > ? AND ((anchor_type = ? AND anchor_id = ?) OR (anchor_type = ? AND anchor_id = ?)) ORDER BY seq ASC LIMIT ?")).
		WithArgs(int64(0), "team", "t-1", "project", "p-1", 10).
		WillReturnRows(sqlmock.NewRows([]string{"seq", "aggregate_type", "aggregate_id", "anchor_type", "anchor_id",
			"event_type", "payload", "created_at", "published_at", "attempts", "last_error"}).
			AddRow(int64(1), "entry", "e1", "team", "t-1", "memory.entry.created", `{}`, now, nil, 0, nil))
	events, err := store.EventsSince(context.Background(), 0, 10, []memory.Anchor{
		{Kind: memory.KindTeam, ID: "t-1"},
		{Kind: memory.KindProject, ID: "p-1"},
	})
	if err != nil {
		t.Fatalf("events since: %v", err)
	}
	if len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("rows = %+v", events)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestEventsSinceEmptyAllowListNoRows(t *testing.T) {
	store, _ := testStore(t)
	// A non-nil empty allow-list is "no anchors permitted": no query at all.
	events, err := store.EventsSince(context.Background(), 0, 10, []memory.Anchor{})
	if err != nil || events != nil {
		t.Fatalf("events = %v, err = %v, want nothing", events, err)
	}
}

func TestMaxSeq(t *testing.T) {
	store, mock := testStore(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) FROM memory_outbox")).
		WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(int64(10)))
	n, err := store.MaxSeq(context.Background())
	if err != nil {
		t.Fatalf("max seq: %v", err)
	}
	if n != 10 {
		t.Fatalf("max = %d, want 10", n)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMarkPublished(t *testing.T) {
	store, mock := testStore(t)
	now := fixedTime()
	mock.ExpectExec(regexp.QuoteMeta("UPDATE memory_outbox SET published_at = ? WHERE seq = ? AND published_at IS NULL")).
		WithArgs(now, int64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := store.MarkPublished(context.Background(), 7, now); err != nil {
		t.Fatalf("mark published: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRecordDeliveryFailure(t *testing.T) {
	store, mock := testStore(t)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE memory_outbox SET attempts = attempts + 1, last_error = ? WHERE seq = ? AND published_at IS NULL")).
		WithArgs("boom", int64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := store.RecordDeliveryFailure(context.Background(), 7, "boom"); err != nil {
		t.Fatalf("record failure: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRefCountForObjectKey(t *testing.T) {
	store, mock := testStore(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM storage_refs WHERE object_key=?")).
		WithArgs("memory-exports/human/h1/x.json").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(2))
	n, err := store.RefCountForObjectKey(context.Background(), "memory-exports/human/h1/x.json")
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Fatalf("n = %d, want 2", n)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
