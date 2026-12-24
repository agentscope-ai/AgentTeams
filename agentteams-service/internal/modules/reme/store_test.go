package reme

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func testStore(t *testing.T) (*MySQL, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return &MySQL{DB: db, Now: func() time.Time { return time.Unix(1700000000, 0).UTC() }}, mock
}

func TestGetNotFound(t *testing.T) {
	store, mock := testStore(t)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT")).
		WithArgs("agent-x").
		WillReturnError(sql.ErrNoRows)
	if _, err := store.Get(context.Background(), "agent-x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestPutUpsert(t *testing.T) {
	store, mock := testStore(t)
	now := time.Unix(1700000000, 0).UTC()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO reme_agent_config")).
		WithArgs("agent-x", "/data/reme/agent-x", "/internal/v1/reme/agent-x", 24000,
			"tok", StatusProvisioned, (*time.Time)(nil), int64(0), int64(0),
			int64(1), now, now).
		WillReturnResult(sqlmock.NewResult(1, 1))
	cfg := &AgentConfig{
		AgentID: "agent-x", WorkspaceDir: "/data/reme/agent-x",
		Endpoint: "/internal/v1/reme/agent-x", ReMePort: 24000,
		APIToken: "tok", Status: StatusProvisioned,
	}
	if err := store.Put(context.Background(), cfg); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSetStatusCAS(t *testing.T) {
	store, mock := testStore(t)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE reme_agent_config SET status")).
		WithArgs(StatusRunning, time.Unix(1700000000, 0).UTC(), "agent-x", int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	next, err := store.SetStatus(context.Background(), "agent-x", StatusRunning, 1)
	if err != nil {
		t.Fatalf("set status: %v", err)
	}
	if next != 2 {
		t.Fatalf("next version = %d, want 2", next)
	}

	// Stale version: no rows affected -> ErrCAS.
	store2, mock2 := testStore(t)
	mock2.ExpectExec(regexp.QuoteMeta("UPDATE reme_agent_config SET status")).
		WithArgs(StatusRunning, time.Unix(1700000000, 0).UTC(), "agent-x", int64(99)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := store2.SetStatus(context.Background(), "agent-x", StatusRunning, 99); !errors.Is(err, ErrCAS) {
		t.Fatalf("err = %v, want ErrCAS", err)
	}
}

func TestMarkActive(t *testing.T) {
	store, mock := testStore(t)
	at := time.Unix(1700000100, 0).UTC()
	mock.ExpectExec(regexp.QuoteMeta("UPDATE reme_agent_config SET last_active_at")).
		WithArgs(at, time.Unix(1700000000, 0).UTC(), "agent-x").
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := store.MarkActive(context.Background(), "agent-x", at); err != nil {
		t.Fatalf("mark active: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSanitizeAgentID(t *testing.T) {
	valid := []string{"agent-1", "AgentX_2.3", "a"}
	for _, id := range valid {
		if _, err := SanitizeAgentID(id); err != nil {
			t.Errorf("SanitizeAgentID(%q) = %v, want ok", id, err)
		}
	}
	invalid := []string{"", "has space", "dot/leading-slash", "-leading-hyphen", "中文", "x:" + "y", strings129()}
	for _, id := range invalid {
		if _, err := SanitizeAgentID(id); err == nil {
			t.Errorf("SanitizeAgentID(%q): want error, got nil", id)
		}
	}
}

func strings129() string {
	b := make([]byte, 129)
	for i := range b {
		b[i] = 'a'
	}
	return string(b)
}

func TestAllocatePortSkipsUsed(t *testing.T) {
	// nil-store manager: the in-memory safety net must win.
	m := NewManager(nil, Config{BasePort: 24000, MaxAgents: 2}, nil)
	m.mu.Lock()
	m.procs["agent-a"] = &proc{cfg: &AgentConfig{AgentID: "agent-a", ReMePort: 24000}}
	m.mu.Unlock()
	port, err := m.allocatePort(context.Background())
	if err != nil {
		t.Fatalf("allocatePort: %v", err)
	}
	if port != 24001 {
		t.Fatalf("port = %d, want 24001", port)
	}

	// Pool exhausted.
	m.mu.Lock()
	m.procs["agent-b"] = &proc{cfg: &AgentConfig{AgentID: "agent-b", ReMePort: 24001}}
	m.mu.Unlock()
	if _, err := m.allocatePort(context.Background()); err == nil {
		t.Fatal("allocatePort on full pool: want error, got nil")
	}
}

func TestBumpGeneration(t *testing.T) {
	store, mock := testStore(t)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE reme_agent_config SET s3_generation = s3_generation + 1")).
		WithArgs(time.Unix(1700000000, 0).UTC(), "agent-x").
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := store.BumpGeneration(context.Background(), "agent-x"); err != nil {
		t.Fatalf("bump generation: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSetPullGeneration(t *testing.T) {
	store, mock := testStore(t)
	mock.ExpectExec(regexp.QuoteMeta("UPDATE reme_agent_config SET s3_pull_gen = ?")).
		WithArgs(int64(7), time.Unix(1700000000, 0).UTC(), "agent-x").
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := store.SetPullGeneration(context.Background(), "agent-x", 7); err != nil {
		t.Fatalf("set pull generation: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
