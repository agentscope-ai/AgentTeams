package knowledge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// indexer_test.go covers the projection builder (agent file selection with
// the memory/digest directory-segment rule, PC probe consumption, edge
// resolution, the team invariant) and the drop-and-rebuild Reindex flow.
// SQL expectations use sqlmock EXACT query matching (byte-identical
// strings from indexer.go), so no regex escaping of ? placeholders.

// Exact SQL strings the Indexer issues (byte-identical to indexer.go).
const (
	selPCAnchors = `SELECT pc_scope_id FROM pc_anchors WHERE anchor_type=? AND anchor_id=?`
	selNodesIdx  = `SELECT node_id, kind, path, title, version, meta, updated_at
	 FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=?`
	selNodesDB = `SELECT node_id, kind, path, title, version, meta, updated_at
		 FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=?`
	selEdges = `SELECT src_id, dst_id, kind FROM knowledge_edges WHERE anchor_type=? AND anchor_id=?`
	delNodes = `DELETE FROM knowledge_nodes WHERE anchor_type=? AND anchor_id=?`
	delEdges = `DELETE FROM knowledge_edges WHERE anchor_type=? AND anchor_id=?`
	insNodes = `INSERT INTO knowledge_nodes
   (anchor_type, anchor_id, node_id, kind, path, title, version, meta, updated_at)
   VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, 0), NULLIF(?, ''), ?)
   ON DUPLICATE KEY UPDATE kind=VALUES(kind), path=VALUES(path), title=VALUES(title),
    version=VALUES(version), meta=VALUES(meta), updated_at=VALUES(updated_at)`
	insEdges = `INSERT INTO knowledge_edges (anchor_type, anchor_id, src_id, dst_id, kind) VALUES (?, ?, ?, ?, ?)
	 ON DUPLICATE KEY UPDATE kind=VALUES(kind)`
)

// newMockDB returns a sql.DB driven by sqlmock with EXACT query matching.
func newMockDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db, mock
}

func testLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

var testNow = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

func strPtr(s string) *string { return &s }

// fakeObjectStore is an in-memory objectStore for tests.
type fakeObjectStore struct {
	objects []S3Object
	bodies  map[string]string
	listErr error
	getErr  error
}

func (f *fakeObjectStore) ListObjects(_ context.Context, prefix string) ([]S3Object, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []S3Object
	for _, o := range f.objects {
		if strings.HasPrefix(o.Key, prefix) {
			out = append(out, o)
		}
	}
	return out, nil
}

func (f *fakeObjectStore) GetObject(_ context.Context, key string) ([]byte, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	b, ok := f.bodies[key]
	if !ok {
		return nil, fmt.Errorf("no such key %s", key)
	}
	return []byte(b), nil
}

// fakePCProbe is an in-memory PCProbe keyed by family; cursor "1" means page
// two. Families with pageErrs always fail; families without pages return an
// empty collection.
type fakePCProbe struct {
	pages    map[string][][]pcArtifactItem
	items    map[string]*pcArtifactItem
	pageErrs map[string]error
	// activeMemoryPages feeds ListActiveMemories (same cursor "1"
	// convention as pages); pageErrs["atomic-memory"] applies to it too.
	activeMemoryPages map[string][][]pcAtomicMemoryRecord
}

func (f *fakePCProbe) ArtifactPage(_ context.Context, _, family, cursor string) ([]pcArtifactItem, string, error) {
	if err := f.pageErrs[family]; err != nil {
		return nil, "", err
	}
	pages := f.pages[family]
	if len(pages) == 0 {
		return nil, "", nil
	}
	var page []pcArtifactItem
	if cursor == "" {
		page = pages[0]
	} else if len(pages) > 1 {
		page = pages[1]
	}
	next := ""
	if cursor == "" && len(pages) > 1 {
		next = "1"
	}
	return page, next, nil
}

func (f *fakePCProbe) Artifact(_ context.Context, _, family, artifactID string) (*pcArtifactItem, error) {
	return f.items[family+"/"+artifactID], nil
}

// ListActiveMemories implements PCProbe. The fake mirrors the real PC
// semantics that only active records are ever returned, so the state
// field here is "active" unless a test sets it otherwise.
func (f *fakePCProbe) ListActiveMemories(_ context.Context, _, cursor string) ([]pcAtomicMemoryRecord, string, error) {
	if err := f.pageErrs["atomic-memory"]; err != nil {
		return nil, "", err
	}
	pages := f.activeMemoryPages["atomic-memory"]
	if len(pages) == 0 {
		return nil, "", nil
	}
	var page []pcAtomicMemoryRecord
	if cursor == "" {
		page = pages[0]
	} else if len(pages) > 1 {
		page = pages[1]
	}
	next := ""
	if cursor == "" && len(pages) > 1 {
		next = "1"
	}
	return page, next, nil
}

func idsOfBuilt(built []builtNode) []string {
	out := make([]string, 0, len(built))
	for _, bn := range built {
		out = append(out, bn.node.ID)
	}
	return out
}

func TestDiscoverAgentOwnersAndGroup(t *testing.T) {
	ix := &Indexer{
		Objects: &fakeObjectStore{objects: []S3Object{
			{Key: "agents/w1/memory/a.md"},
			{Key: "agents/w1/.qwenpaw/workspaces/default/memory/2026-12-01.md"},
			{Key: "agents/w2/.qwenpaw/workspaces/default/memory/notes.md"},
			{Key: "agents/w3/.qwenpaw/workspaces/default/digest/d.md"},
			{Key: "agents/w4/runtime/x.md"},
			{Key: "agents/w5/.qwenpaw/workspaces/default/memory/"},
		}},
	}
	owners, err := ix.DiscoverAgentOwners(context.Background())
	if err != nil {
		t.Fatalf("DiscoverAgentOwners: %v", err)
	}
	want := []string{"w1", "w2", "w3"}
	if strings.Join(owners, ",") != strings.Join(want, ",") {
		t.Fatalf("owners = %v, want %v", owners, want)
	}
	for rel, expected := range map[string]string{
		"memory/a.md": "memory",
		".qwenpaw/workspaces/default/memory/notes.md": "memory",
		".qwenpaw/workspaces/default/digest/d.md":     "digest",
	} {
		if got := agentGroupOf(rel); got != expected {
			t.Errorf("agentGroupOf(%q) = %q, want %q", rel, got, expected)
		}
	}
}

func TestAgentKindOf(t *testing.T) {
	cases := []struct{ path, want string }{
		{"memory/2026-11-17.md", KindDaily},
		{"memory/2026-11-17/notes.md", KindDaily},
		{"memory/2026-11-17/2026-11-17.md", KindDaily},
		{"memory/draft.md", KindMemory},
		{"memory/archive/old.md", KindMemory},
		{"digest/weekly.md", KindDigest},
		{".qwenpaw/workspaces/default/memory/2026-11-19.md", KindDaily},
		{".qwenpaw/workspaces/default/memory/2026-11-19/coord-flow.md", KindDaily},
		{".qwenpaw/workspaces/default/memory/notes.md", KindMemory},
		{".qwenpaw/workspaces/default/digest/procedure/flow.md", KindDigest},
	}
	for _, c := range cases {
		if got := agentKindOf(c.path); got != c.want {
			t.Errorf("agentKindOf(%q) = %q, want %q", c.path, got, c.want)
		}
	}
}

func TestAgentPathSelection(t *testing.T) {
	for _, p := range []string{
		"memory/a.md",
		"digest/procedure/b.md",
		".qwenpaw/workspaces/default/memory/2026-11-19.md",
		"deep/nested/memory/x.md",
	} {
		if !agentPathSelected(p) {
			t.Errorf("agentPathSelected(%q) = false, want true", p)
		}
	}
	for _, p := range []string{
		"runtime/notes.md",                       // no memory/digest dir segment
		"memory.md",                              // file named like the dir
		"a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p/q/r.md", // beyond max depth
	} {
		if agentPathSelected(p) {
			t.Errorf("agentPathSelected(%q) = true, want false", p)
		}
	}
	for _, p := range []string{
		".qwenpaw.secret/cred.md",
		"root/.mc.bin",
		"plugins/skill.md",
		"governance/rules.md",
		"state.db-wal",
	} {
		if !agentPathExcluded(p) {
			t.Errorf("agentPathExcluded(%q) = false, want true", p)
		}
	}
}

func TestFirstHeading(t *testing.T) {
	if got := firstHeading("# Title\nbody"); got != "Title" {
		t.Errorf("firstHeading H1 = %q", got)
	}
	if got := firstHeading("no heading here"); got != "" {
		t.Errorf("firstHeading plain = %q", got)
	}
	if got := firstHeading("## Sub only"); got != "" {
		t.Errorf("firstHeading H2 = %q", got)
	}
	if got := firstHeading(""); got != "" {
		t.Errorf("firstHeading empty = %q", got)
	}
}

func TestAgentProjection(t *testing.T) {
	ctx := context.Background()
	t1 := time.Date(2026, 11, 17, 8, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 18, 9, 30, 0, 0, time.UTC)
	aBody := "# Daily A\n\nSee [[memory/2026-11-17/notes.md]] and [[b]] and [[notes]] plus [[missing]] and [[2026-11-18.md|alias]] and [[memory/2026-11-17.md|self]].\nSources: memory/draft.md\n"
	notesBody := "# Notes\nbody\n"
	bBody := "# Note B\nbody\n来源：inner\n"
	draftBody := "# Draft\n"
	innerBody := "# Inner\n"
	weeklyBody := "# Weekly\n"
	qwBody := "# QW Daily\n"

	keys := []string{
		"agents/w1/memory/2026-11-17.md",
		"agents/w1/memory/2026-11-17/notes.md",
		"agents/w1/memory/b.md",
		"agents/w1/memory/draft.md",
		"agents/w1/memory/inner.md",
		"agents/w1/digest/weekly.md",
		"agents/w1/.qwenpaw/workspaces/default/memory/2026-11-18.md",
		"agents/w1/.qwenpaw.secret/cred.md",
		"agents/w1/runtime/health.json",
	}
	bodies := map[string]string{
		keys[0]: aBody, keys[1]: notesBody, keys[2]: bBody, keys[3]: draftBody,
		keys[4]: innerBody, keys[5]: weeklyBody, keys[6]: qwBody,
		"agents/w1/.qwenpaw.secret/cred.md": "secret",
		"agents/w1/runtime/health.json":     "{}",
	}
	var objects []S3Object
	for _, k := range keys {
		objects = append(objects, S3Object{Key: k, Size: int64(len(bodies[k])), LastModified: t1})
	}
	objects[6].LastModified = t2

	store := &fakeObjectStore{objects: objects, bodies: bodies}
	x := &Indexer{Objects: store, Bucket: "bkt", Log: testLog(), Now: func() time.Time { return testNow }}

	built, edges, err := x.agentProjection(ctx, "w1")
	if err != nil {
		t.Fatalf("agentProjection: %v", err)
	}
	if len(built) != 7 {
		t.Fatalf("nodes = %d, want 7: %v", len(built), idsOfBuilt(built))
	}

	byID := map[string]*builtNode{}
	for i := range built {
		byID[built[i].node.ID] = &built[i]
	}

	daily := byID["memory/2026-11-17.md"].node
	if daily.Kind != KindDaily || daily.Label != "Daily A" || daily.Scope != "agent:w1" ||
		daily.Group != "memory" || daily.OriginAgent != "w1" || daily.ContentType != "text/markdown" ||
		!daily.Resolved || !daily.Indexed {
		t.Errorf("daily node fields wrong: %+v", daily)
	}
	if !daily.UpdatedAt.Equal(t1) {
		t.Errorf("daily UpdatedAt = %v, want %v", daily.UpdatedAt, t1)
	}
	if daily.ContentRef == nil || daily.ContentRef.Kind != "external" ||
		daily.ContentRef.URI != "s3://bkt/agents/w1/memory/2026-11-17.md" {
		t.Errorf("daily ContentRef wrong: %+v", daily.ContentRef)
	}
	sum := sha256.Sum256([]byte(aBody))
	if daily.ContentRef.SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("daily SHA256 = %q", daily.ContentRef.SHA256)
	}

	var meta nodeMeta
	if err := json.Unmarshal([]byte(byID["memory/2026-11-17.md"].meta), &meta); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	if meta.URI != "s3://bkt/agents/w1/memory/2026-11-17.md" || meta.NodeScope != "agent:w1" ||
		meta.Group != "memory" || meta.OriginAgent != "w1" || meta.SizeBytes != int64(len(aBody)) ||
		meta.LastModified != t1.Format(time.RFC3339) {
		t.Errorf("meta fields wrong: %+v", meta)
	}
	if !strings.HasPrefix(meta.Snippet, "# Daily A") {
		t.Errorf("meta.Snippet = %q", meta.Snippet)
	}

	qw := byID[".qwenpaw/workspaces/default/memory/2026-11-18.md"].node
	if qw.Kind != KindDaily || qw.Group != "memory" || qw.ContentType != "text/markdown" {
		t.Errorf("qwenpaw-layout node fields wrong: %+v", qw)
	}
	if !qw.UpdatedAt.Equal(t2) {
		t.Errorf("qwenpaw UpdatedAt = %v, want %v", qw.UpdatedAt, t2)
	}
	if qw.ContentRef == nil || qw.ContentRef.URI != "s3://bkt/agents/w1/.qwenpaw/workspaces/default/memory/2026-11-18.md" {
		t.Errorf("qwenpaw ContentRef wrong: %+v", qw.ContentRef)
	}

	if byID["digest/weekly.md"].node.Kind != KindDigest {
		t.Error("digest kind wrong")
	}
	if byID["memory/inner.md"].node.Kind != KindMemory {
		t.Error("inner kind wrong")
	}

	wantEdges := map[Edge]bool{
		{Source: "memory/2026-11-17.md", Target: "memory/2026-11-17/notes.md", Kind: EdgeWikilink}: true,
		{Source: "memory/2026-11-17.md", Target: "memory/b.md", Kind: EdgeWikilink}:                true,
		{Source: "memory/2026-11-17.md", Target: "memory/draft.md", Kind: EdgeSource}:              true,
		{Source: "memory/b.md", Target: "memory/inner.md", Kind: EdgeSource}:                       true,
	}
	if len(edges) != len(wantEdges) {
		t.Fatalf("edges = %d, want %d: %v", len(edges), len(wantEdges), edges)
	}
	for _, e := range edges {
		if !wantEdges[e] {
			t.Errorf("unexpected edge %v", e)
		}
	}
}

func TestAgentProjectionStoreErrors(t *testing.T) {
	ctx := context.Background()
	x := &Indexer{Objects: &fakeObjectStore{listErr: errors.New("bucket gone")}, Bucket: "bkt", Log: testLog()}
	if _, _, err := x.agentProjection(ctx, "w1"); err == nil || !strings.Contains(err.Error(), "list agent scope root") {
		t.Fatalf("list error = %v, want wrapped list failure", err)
	}

	key := "agents/w1/memory/a.md"
	readErr := errors.New("forbidden")
	x2 := &Indexer{
		Objects: &fakeObjectStore{
			objects: []S3Object{{Key: key, Size: 5}},
			getErr:  readErr,
		},
		Bucket: "bkt", Log: testLog(), Now: func() time.Time { return testNow },
	}
	built, edges, err := x2.agentProjection(ctx, "w1")
	if err == nil || !strings.Contains(err.Error(), "read agent file") || !errors.Is(err, readErr) {
		t.Fatalf("agentProjection with unreadable file = %v, want wrapped read error", err)
	}
	if len(built) != 0 || len(edges) != 0 {
		t.Fatalf("failed projection must return no partial nodes: nodes=%d edges=%d", len(built), len(edges))
	}
}

func TestAgentProjectionUnwired(t *testing.T) {
	x := &Indexer{Bucket: "bkt", Log: testLog()}
	if _, _, err := x.agentProjection(context.Background(), "w1"); !errors.Is(err, ErrBackendNotWired) {
		t.Fatalf("err = %v, want ErrBackendNotWired", err)
	}
}

func TestPCProjection(t *testing.T) {
	ctx := context.Background()
	db, mock := newMockDB(t)
	mock.ExpectQuery(selPCAnchors).WithArgs("project", "p1").
		WillReturnRows(sqlmock.NewRows([]string{"pc_scope_id"}).AddRow("pc-p1"))

	itemP1 := pcArtifactItem{
		ScopeID: "pc-p1", Family: "profile", ArtifactID: "p-1", Revision: 3,
		Title: strPtr("Profile One"),
		Artifacts: []pcArtifactRef{
			{Family: "handoff", ArtifactID: "h-1", Revision: 1},
			{Family: "skill", ArtifactID: "s-9", Revision: 1}, // ghost: family failed to load
		},
	}
	itemP2 := pcArtifactItem{ScopeID: "pc-p1", Family: "profile", ArtifactID: "p-2", Revision: 1}
	itemP3 := pcArtifactItem{ScopeID: "pc-p1", Family: "profile", ArtifactID: "p-3", Revision: 1}
	itemH1 := pcArtifactItem{
		ScopeID: "pc-p1", Family: "handoff", ArtifactID: "h-1", Revision: 1,
		Title:   strPtr("Handoff H"),
		Sources: []pcSourceRef{{SourceType: "url", SourceID: "https://example.com"}},
	}
	itemD1 := pcArtifactItem{ScopeID: "pc-p1", Family: "prompt", ArtifactID: "d-1", Revision: 2}

	probe := &fakePCProbe{
		pages: map[string][][]pcArtifactItem{
			"profile": {{itemP1, itemP2}, {itemP3}},
			"handoff": {{itemH1}},
			"prompt":  {{itemD1}},
		},
		items: map[string]*pcArtifactItem{"profile/p-1": &itemP1},
	}
	x := &Indexer{DB: db, PC: probe, Log: testLog(), Now: func() time.Time { return testNow }}

	built, edges, err := x.pcProjection(ctx, ScopeProject, "p1")
	if err != nil {
		t.Fatalf("pcProjection: %v", err)
	}
	if len(built) != 5 {
		t.Fatalf("nodes = %d, want 5: %v", len(built), idsOfBuilt(built))
	}

	byID := map[string]*builtNode{}
	for i := range built {
		byID[built[i].node.ID] = &built[i]
	}
	p1 := byID["profile/p-1"].node
	if p1.Kind != KindProfile || p1.Label != "Profile One" || p1.Scope != "project:p1" ||
		p1.Group != "profile" || p1.ContentType != "application/json" || p1.Path != "profile/p-1" {
		t.Errorf("p-1 fields wrong: %+v", p1)
	}
	if p1.ContentRef == nil || p1.ContentRef.Kind != "pc" || p1.ContentRef.ScopeID != "pc-p1" ||
		p1.ContentRef.Family != "profile" || p1.ContentRef.ArtifactID != "p-1" || p1.ContentRef.Revision != "3" {
		t.Errorf("p-1 ContentRef wrong: %+v", p1.ContentRef)
	}
	if !p1.UpdatedAt.Equal(testNow) {
		t.Errorf("p-1 UpdatedAt = %v, want now", p1.UpdatedAt)
	}

	var meta nodeMeta
	if err := json.Unmarshal([]byte(byID["profile/p-1"].meta), &meta); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	if meta.PcScopeID != "pc-p1" || meta.Family != "profile" || meta.ArtifactID != "p-1" ||
		meta.Revision != 3 || meta.NodeScope != "project:p1" || meta.Group != "profile" {
		t.Errorf("meta fields wrong: %+v", meta)
	}

	if byID["profile/p-2"].node.Label != "p-2" {
		t.Errorf("p-2 Label = %q, want artifact-id fallback", byID["profile/p-2"].node.Label)
	}
	if byID["prompt/d-1"].node.Kind != KindDocument {
		t.Errorf("d-1 kind = %q, want document", byID["prompt/d-1"].node.Kind)
	}

	// exactly one reference edge: profile/p-1 -> handoff/h-1 (the ghost skill
	// target is dropped; sources[] are never projected)
	want := Edge{Source: "profile/p-1", Target: "handoff/h-1", Kind: EdgeReference}
	if len(edges) != 1 || edges[0] != want {
		t.Fatalf("edges = %v, want [%v]", edges, want)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// TestPCProjectionAtomicMemoryStateFilter pins the W4 regression: PC's
// generic artifact collection route lists forgotten (tombstoned) memory
// records (verified live on 2026-12-16: human:pc-test returned 5 items,
// 2 of them forgotten), so enumerating the family through that route
// leaks tombstones into knowledge_nodes forever. The projection must
// enumerate atomic-memory through the state-filtered list instead.
func TestPCProjectionAtomicMemoryStateFilter(t *testing.T) {
	ctx := context.Background()
	db, mock := newMockDB(t)
	mock.ExpectQuery(selPCAnchors).WithArgs("human", "h1").
		WillReturnRows(sqlmock.NewRows([]string{"pc_scope_id"}).AddRow("pc-h1"))

	live := pcAtomicMemoryRecord{
		Artifact: pcAtomicArtifactRef{Family: "atomic-memory", ArtifactID: "art-live", Revision: 2},
		Kind:     "fact", Text: "live entry", State: "active", StateVersion: 1,
	}
	// Simulates the real PC live behavior: the raw collection listing
	// carries the forgotten record alongside live ones. The old
	// (collection-route) enumeration would have projected both.
	rawListPage := []pcArtifactItem{
		{ScopeID: "pc-h1", Family: "atomic-memory", ArtifactID: "art-live", Revision: 2},
		{ScopeID: "pc-h1", Family: "atomic-memory", ArtifactID: "art-forgotten", Revision: 1},
	}
	// And a record the upstream would only return in a non-active state
	// if its own filter regressed: it must never be projected.
	sneaky := pcAtomicMemoryRecord{
		Artifact: pcAtomicArtifactRef{Family: "atomic-memory", ArtifactID: "art-should-not-show"},
		Kind:     "fact", Text: "tombstone slipped upstream", State: "forgotten", StateVersion: 2,
	}

	probe := &fakePCProbe{
		pages: map[string][][]pcArtifactItem{
			"atomic-memory": {rawListPage}, // unused by the fixed code path
			"profile":       {{pcArtifactItem{ScopeID: "pc-h1", Family: "profile", ArtifactID: "prof-1", Revision: 1}}},
		},
		activeMemoryPages: map[string][][]pcAtomicMemoryRecord{
			"atomic-memory": {{live, sneaky}},
		},
	}
	x := &Indexer{DB: db, PC: probe, Log: testLog(), Now: func() time.Time { return testNow }}

	built, _, err := x.pcProjection(ctx, ScopeHuman, "h1")
	if err != nil {
		t.Fatalf("pcProjection: %v", err)
	}
	ids := idsOfBuilt(built)
	if len(ids) != 2 {
		t.Fatalf("nodes = %v, want exactly [atomic-memory/art-live profile/prof-1]", ids)
	}
	for _, id := range ids {
		switch id {
		case "atomic-memory/art-live", "profile/prof-1":
		default:
			t.Fatalf("unexpected node %q projected (tombstone leak?): %v", id, ids)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// TestPCProjectionAtomicMemoryListFails pins the fail-closed contract on the
// new enumeration: a failing atomic-memory list aborts the projection instead
// of replacing the existing rows with a partial result.
func TestPCProjectionAtomicMemoryListFails(t *testing.T) {
	ctx := context.Background()
	db, mock := newMockDB(t)
	mock.ExpectQuery(selPCAnchors).WithArgs("human", "h2").
		WillReturnRows(sqlmock.NewRows([]string{"pc_scope_id"}).AddRow("pc-h2"))

	probe := &fakePCProbe{
		pages: map[string][][]pcArtifactItem{
			"profile": {{pcArtifactItem{ScopeID: "pc-h2", Family: "profile", ArtifactID: "prof-2", Revision: 1}}},
		},
		pageErrs: map[string]error{"atomic-memory": errors.New("list endpoint down")},
	}
	x := &Indexer{DB: db, PC: probe, Log: testLog(), Now: func() time.Time { return testNow }}

	built, _, err := x.pcProjection(ctx, ScopeHuman, "h2")
	if err == nil || !strings.Contains(err.Error(), "probe powercontext family") {
		t.Fatalf("pcProjection with one failing family = %v, want wrapped probe error", err)
	}
	if len(built) != 0 {
		t.Fatalf("failed projection returned partial nodes: %v", idsOfBuilt(built))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestPCProjectionProbeUnreachable(t *testing.T) {
	ctx := context.Background()
	db, mock := newMockDB(t)
	mock.ExpectQuery(selPCAnchors).WithArgs("team", "t1").
		WillReturnRows(sqlmock.NewRows([]string{"pc_scope_id"}).AddRow("pc-t1"))
	probe := &fakePCProbe{pageErrs: map[string]error{
		"profile": errors.New("down"), "handoff": errors.New("down"), "experience": errors.New("down"),
		"skill": errors.New("down"), "prompt": errors.New("down"),
		"atomic-memory": errors.New("down"), "topic-memory": errors.New("down"),
	}}
	x := &Indexer{DB: db, PC: probe, Log: testLog(), Now: func() time.Time { return testNow }}
	built, edges, err := x.pcProjection(ctx, ScopeTeam, "t1")
	if err == nil || !strings.Contains(err.Error(), "probe powercontext family") {
		t.Fatalf("probe-down pcProjection = %v, want wrapped probe error", err)
	}
	if len(built) != 0 || len(edges) != 0 {
		t.Fatalf("failed probe must return no partial nodes: nodes=%d edges=%d", len(built), len(edges))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestPCProjectionNoAnchor(t *testing.T) {
	ctx := context.Background()
	db, mock := newMockDB(t)
	mock.ExpectQuery(selPCAnchors).WithArgs("human", "alice").WillReturnError(sql.ErrNoRows)
	x := &Indexer{DB: db, PC: &fakePCProbe{}, Log: testLog()}
	built, edges, err := x.pcProjection(ctx, ScopeHuman, "alice")
	if err != nil {
		t.Fatalf("pcProjection without anchor = %v, want nil", err)
	}
	if len(built) != 0 || len(edges) != 0 {
		t.Fatal("no anchor must project nothing")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestPCProjectionProbeUnconfigured(t *testing.T) {
	ctx := context.Background()
	db, mock := newMockDB(t)
	mock.ExpectQuery(selPCAnchors).WithArgs("project", "p1").
		WillReturnRows(sqlmock.NewRows([]string{"pc_scope_id"}).AddRow("pc-p1"))
	x := &Indexer{DB: db, Log: testLog()}
	if _, _, err := x.pcProjection(ctx, ScopeProject, "p1"); !errors.Is(err, ErrBackendNotWired) {
		t.Fatalf("err = %v, want ErrBackendNotWired", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestFilterTeamInvariant(t *testing.T) {
	teamA := Node{ID: "team/a", Scope: "team:t1"}
	human := Node{ID: "human:alice/note.md", Scope: "human:alice"}
	teamB := Node{ID: "team/b", Scope: "team:t1"}
	e1 := Edge{Source: "team/a", Target: "human:alice/note.md", Kind: EdgeWikilink}
	e2 := Edge{Source: "team/a", Target: "team/b", Kind: EdgeWikilink}
	e3 := Edge{Source: "human:alice/note.md", Target: "team/b", Kind: EdgeSource}

	nodes, edges := filterTeamInvariant("team:t1", []Node{teamA, human, teamB}, []Edge{e1, e2, e3})
	if len(nodes) != 2 || nodes[0].ID != "team/a" || nodes[1].ID != "team/b" {
		t.Fatalf("team nodes = %v, want [team/a team/b]", nodes)
	}
	if len(edges) != 1 || edges[0] != e2 {
		t.Fatalf("team edges = %v, want [%v]", edges, e2)
	}

	n2, e2r := filterTeamInvariant("agent:w1", []Node{teamA, human}, []Edge{e1})
	if len(n2) != 2 || len(e2r) != 1 {
		t.Fatalf("non-team scope must pass through: %v %v", n2, e2r)
	}
}

func TestApplyTeamInvariant(t *testing.T) {
	built := []builtNode{
		{node: Node{ID: "team/a", Scope: "team:t1"}, meta: "{}"},
		{node: Node{ID: "human:alice/note.md", Scope: "human:alice"}, meta: "{}"},
		{node: Node{ID: "team/b", Scope: "team:t1"}, meta: "{}"},
	}
	edges := []Edge{{Source: "team/a", Target: "human:alice/note.md", Kind: EdgeWikilink}}
	out, outEdges := applyTeamInvariant("team:t1", built, edges)
	if len(out) != 2 || out[0].node.ID != "team/a" || out[1].node.ID != "team/b" {
		t.Fatalf("applyTeamInvariant built = %v", idsOfBuilt(out))
	}
	if len(outEdges) != 0 {
		t.Fatalf("applyTeamInvariant edges = %v", outEdges)
	}
}

func TestVersionOfIgnoresUpdatedAt(t *testing.T) {
	base := []Node{{ID: "a", Kind: KindMemory}, {ID: "b", Kind: KindDigest}}
	stamped := []Node{
		{ID: "a", Kind: KindMemory, UpdatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		{ID: "b", Kind: KindDigest, UpdatedAt: time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC)},
	}
	if versionOf("team:t1", base, nil) != versionOf("team:t1", stamped, nil) {
		t.Error("UpdatedAt stamps must not change the projection version")
	}
	contentChanged := []Node{{ID: "a", Kind: KindMemory, Label: "X"}, {ID: "b", Kind: KindDigest}}
	if versionOf("team:t1", base, nil) == versionOf("team:t1", contentChanged, nil) {
		t.Error("content changes must change the projection version")
	}
	edgeOnly := []Edge{{Source: "a", Target: "b", Kind: EdgeSource}}
	if versionOf("team:t1", base, nil) == versionOf("team:t1", base, edgeOnly) {
		t.Error("edge changes must change the projection version")
	}
}

func TestNodeFromRowMetaRestore(t *testing.T) {
	agentMeta := `{"uri":"s3://bkt/agents/w1/memory/draft.md","sha256":"abc123","size_bytes":10,"last_modified":"2026-11-17T12:00:00Z","snippet":"Draft","node_scope":"agent:w1","group":"memory","origin_agent":"w1"}`
	node, meta := nodeFromRow("agent:w1", "memory/draft.md", "memory", "memory/draft.md", "Draft", 0, agentMeta, testNow)
	if node.Scope != "agent:w1" || node.Group != "memory" || node.OriginAgent != "w1" || node.Label != "Draft" {
		t.Errorf("agent row restore wrong: %+v", node)
	}
	if node.ContentRef == nil || node.ContentRef.Kind != "external" ||
		node.ContentRef.URI != "s3://bkt/agents/w1/memory/draft.md" || node.ContentRef.SHA256 != "abc123" {
		t.Errorf("agent ContentRef wrong: %+v", node.ContentRef)
	}
	if node.ContentType != "text/markdown" || meta.NodeScope != "agent:w1" {
		t.Errorf("agent meta restore wrong: %q %+v", node.ContentType, meta)
	}

	pcMeta := `{"pc_scope_id":"pc-9","family":"profile","artifact_id":"a-1","revision":7,"node_scope":"project:p9","group":"profile"}`
	pnode, _ := nodeFromRow("project:p9", "profile/a-1", "profile", "profile/a-1", "", 0, pcMeta, testNow)
	if pnode.Label != "profile/a-1" {
		t.Errorf("empty title must fall back to node id, got %q", pnode.Label)
	}
	if pnode.ContentRef == nil || pnode.ContentRef.Kind != "pc" || pnode.ContentRef.ScopeID != "pc-9" ||
		pnode.ContentRef.Family != "profile" || pnode.ContentRef.ArtifactID != "a-1" ||
		pnode.ContentRef.Revision != "7" {
		t.Errorf("pc ContentRef wrong: %+v", pnode.ContentRef)
	}
	if pnode.ContentType != "application/json" || pnode.Scope != "project:p9" {
		t.Errorf("pc meta restore wrong: %q %q", pnode.ContentType, pnode.Scope)
	}
}

// reindexAgentFixture builds a one-file agent scope plus its Indexer and
// mock DB so the Reindex tests can seed expectations from the exact
// projection the builder produces.
func reindexAgentFixture(t *testing.T) (*Indexer, sqlmock.Sqlmock, []builtNode, []Edge, time.Time) {
	t.Helper()
	body := "# Draft\n"
	lastMod := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	key := "agents/w1/memory/draft.md"
	store := &fakeObjectStore{
		objects: []S3Object{{Key: key, Size: int64(len(body)), LastModified: lastMod}},
		bodies:  map[string]string{key: body},
	}
	db, mock := newMockDB(t)
	x := &Indexer{DB: db, Objects: store, Bucket: "bkt", Log: testLog(), Now: func() time.Time { return testNow }}
	built, edges, err := x.agentProjection(context.Background(), "w1")
	if err != nil || len(built) != 1 {
		t.Fatalf("agentProjection fixture: %v (nodes=%d)", err, len(built))
	}
	return x, mock, built, edges, lastMod
}

func TestIndexerReindexAgentScope(t *testing.T) {
	x, mock, built, _, lastMod := reindexAgentFixture(t)

	// Old rows identical to the new projection => Changed must be false.
	nodeRows := sqlmock.NewRows([]string{"node_id", "kind", "path", "title", "version", "meta", "updated_at"})
	nodeRows.AddRow(built[0].node.ID, built[0].node.Kind, built[0].node.Path, built[0].node.Label, int64(0), built[0].meta, lastMod)
	edgeRows := sqlmock.NewRows([]string{"src_id", "dst_id", "kind"})
	mock.ExpectQuery(selNodesIdx).WithArgs("agent", "w1").WillReturnRows(nodeRows)
	mock.ExpectQuery(selEdges).WithArgs("agent", "w1").WillReturnRows(edgeRows)
	mock.ExpectBegin()
	mock.ExpectExec(delNodes).WithArgs("agent", "w1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(delEdges).WithArgs("agent", "w1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(insNodes).WithArgs("agent", "w1", built[0].node.ID, built[0].node.Kind, built[0].node.Path, built[0].node.Label, int64(0), built[0].meta, lastMod).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	res, err := x.Reindex(context.Background(), "agent:w1")
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if res.Changed {
		t.Error("Changed = true, want false (identical content)")
	}
	if res.Nodes != 1 || res.Edges != 0 {
		t.Errorf("counts = %d/%d, want 1/0", res.Nodes, res.Edges)
	}
	if res.Version == "" {
		t.Error("Version must be set")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// TestIndexerReindexNullBaselineRow guards the reindex path against the
// same d41 baseline rows: a knowledge_nodes row with NULL title and
// NULL version must survive the pre-rebuild loadProjection scan
// instead of failing Reindex with a SQL scan error.
func TestIndexerReindexNullBaselineRow(t *testing.T) {
	x, mock, built, _, lastMod := reindexAgentFixture(t)
	nodeRows := sqlmock.NewRows([]string{"node_id", "kind", "path", "title", "version", "meta", "updated_at"})
	nodeRows.AddRow(built[0].node.ID, built[0].node.Kind, built[0].node.Path, nil, nil, built[0].meta, lastMod)
	edgeRows := sqlmock.NewRows([]string{"src_id", "dst_id", "kind"})
	mock.ExpectQuery(selNodesIdx).WithArgs("agent", "w1").WillReturnRows(nodeRows)
	mock.ExpectQuery(selEdges).WithArgs("agent", "w1").WillReturnRows(edgeRows)
	mock.ExpectBegin()
	mock.ExpectExec(delNodes).WithArgs("agent", "w1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(delEdges).WithArgs("agent", "w1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(insNodes).WithArgs("agent", "w1", built[0].node.ID, built[0].node.Kind, built[0].node.Path, built[0].node.Label, int64(0), built[0].meta, lastMod).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	if _, err := x.Reindex(context.Background(), "agent:w1"); err != nil {
		t.Fatalf("Reindex over NULL baseline row: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestIndexerReindexNewScope(t *testing.T) {
	x, mock, built, _, lastMod := reindexAgentFixture(t)
	mock.ExpectQuery(selNodesIdx).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "kind", "path", "title", "version", "meta", "updated_at"}))
	mock.ExpectQuery(selEdges).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"src_id", "dst_id", "kind"}))
	mock.ExpectBegin()
	mock.ExpectExec(delNodes).WithArgs("agent", "w1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(delEdges).WithArgs("agent", "w1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(insNodes).WithArgs("agent", "w1", built[0].node.ID, built[0].node.Kind, built[0].node.Path, built[0].node.Label, int64(0), built[0].meta, lastMod).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	res, err := x.Reindex(context.Background(), "agent:w1")
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if !res.Changed {
		t.Error("Changed = false, want true (fresh scope)")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// TestIndexerReindexAgentReadFailurePreservesRows injects a transient
// object-read failure after the old projection is loaded. Reindex must return
// the read error before rewriteScope, so no DELETE/INSERT transaction runs and
// the previously indexed rows remain authoritative.
func TestIndexerReindexAgentReadFailurePreservesRows(t *testing.T) {
	x, mock, built, _, lastMod := reindexAgentFixture(t)
	store, ok := x.Objects.(*fakeObjectStore)
	if !ok {
		t.Fatal("fixture store is not a fakeObjectStore")
	}
	store.getErr = errors.New("transient s3 read failure")

	nodeRows := sqlmock.NewRows([]string{"node_id", "kind", "path", "title", "version", "meta", "updated_at"})
	nodeRows.AddRow(built[0].node.ID, built[0].node.Kind, built[0].node.Path, built[0].node.Label, int64(0), built[0].meta, lastMod)
	edgeRows := sqlmock.NewRows([]string{"src_id", "dst_id", "kind"})
	mock.ExpectQuery(selNodesIdx).WithArgs("agent", "w1").WillReturnRows(nodeRows)
	mock.ExpectQuery(selEdges).WithArgs("agent", "w1").WillReturnRows(edgeRows)

	_, err := x.Reindex(context.Background(), "agent:w1")
	if err == nil || !strings.Contains(err.Error(), "read agent file") || !strings.Contains(err.Error(), "transient s3 read failure") {
		t.Fatalf("Reindex error = %v, want wrapped transient read failure", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("Reindex must abort before rewriteScope: unmet/unexpected SQL: %v", err)
	}
}

// TestIndexerReindexProbeFailurePreservesRows is the PowerContext twin: a
// failing family probe aborts Reindex before rewriteScope instead of letting
// the family contribute zero nodes and deleting the old projection.
func TestIndexerReindexProbeFailurePreservesRows(t *testing.T) {
	db, mock := newMockDB(t)
	oldMeta := `{"pc_scope_id":"pc-p1","family":"profile","artifact_id":"p-1","node_scope":"project:p1","group":"profile"}`
	nodeRows := sqlmock.NewRows([]string{"node_id", "kind", "path", "title", "version", "meta", "updated_at"})
	nodeRows.AddRow("profile/p-1", "profile", "profile/p-1", "Old Profile", int64(0), oldMeta, testNow)
	edgeRows := sqlmock.NewRows([]string{"src_id", "dst_id", "kind"}).
		AddRow("profile/p-1", "handoff/h-1", "reference")
	mock.ExpectQuery(selNodesIdx).WithArgs("project", "p1").WillReturnRows(nodeRows)
	mock.ExpectQuery(selEdges).WithArgs("project", "p1").WillReturnRows(edgeRows)
	mock.ExpectQuery(selPCAnchors).WithArgs("project", "p1").
		WillReturnRows(sqlmock.NewRows([]string{"pc_scope_id"}).AddRow("pc-p1"))
	probe := &fakePCProbe{pageErrs: map[string]error{"skill": errors.New("pc transient outage")}}
	x := &Indexer{DB: db, PC: probe, Log: testLog(), Now: func() time.Time { return testNow }}

	_, err := x.Reindex(context.Background(), "project:p1")
	if err == nil || !strings.Contains(err.Error(), "probe powercontext family skill") || !strings.Contains(err.Error(), "pc transient outage") {
		t.Fatalf("Reindex error = %v, want wrapped probe failure", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("Reindex must abort before rewriteScope: unmet/unexpected SQL: %v", err)
	}
}

func TestIndexerReindexInvalidScope(t *testing.T) {
	db, mock := newMockDB(t)
	x := &Indexer{DB: db, Log: testLog()}
	if _, err := x.Reindex(context.Background(), "bogus"); err == nil || !strings.Contains(err.Error(), "invalid scope id") {
		t.Fatalf("err = %v, want invalid scope id", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("no SQL must have run: %v", err)
	}
}

func TestIndexerReindexAgentUnwired(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(selNodesIdx).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"node_id", "kind", "path", "title", "version", "meta", "updated_at"}))
	mock.ExpectQuery(selEdges).WithArgs("agent", "w1").
		WillReturnRows(sqlmock.NewRows([]string{"src_id", "dst_id", "kind"}))
	x := &Indexer{DB: db, Log: testLog()}
	if _, err := x.Reindex(context.Background(), "agent:w1"); !errors.Is(err, ErrBackendNotWired) {
		t.Fatalf("err = %v, want ErrBackendNotWired", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}
