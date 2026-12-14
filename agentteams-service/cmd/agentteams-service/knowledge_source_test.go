package main

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestKnowledgeSourceFromEnv(t *testing.T) {
	fixture, err := filepath.Abs("../../internal/modules/knowledge/testdata/fixture.json")
	if err != nil {
		t.Fatalf("fixture path: %v", err)
	}

	cases := []struct {
		name        string
		fixturePath string
		backend     string
		memPool     bool
		wantName    string
		wantScopes  int
	}{
		{name: "default is the honest not-wired source", wantName: "unwired"},
		{name: "fixture env loads the reference projection", fixturePath: fixture, wantName: "memory", wantScopes: 8},
		{name: "backend=fixture serves the empty reference catalog", backend: "fixture", wantName: "memory", wantScopes: 0},
		{name: "unreadable fixture falls back to not-wired", fixturePath: "/nonexistent/knowledge-fixture.json", wantName: "unwired"},
		{name: "mem pool available selects the DB projection source", memPool: true, wantName: "db"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.fixturePath != "" {
				t.Setenv("AGENTTEAMS_SERVICE_KNOWLEDGE_FIXTURE", tc.fixturePath)
			}
			if tc.backend != "" {
				t.Setenv("AGENTTEAMS_SERVICE_KNOWLEDGE_BACKEND", tc.backend)
			}
			var memPool *sql.DB
			if tc.memPool {
				memPool = mockPool(t)
			}
			source := knowledgeSourceFromEnv(discardLogger(), nil, memPool)
			if source.Name() != tc.wantName {
				t.Fatalf("source = %q, want %q", source.Name(), tc.wantName)
			}
			if tc.wantName != "memory" {
				return
			}
			scopes, err := source.Scopes(context.Background())
			if err != nil {
				t.Fatalf("scopes: %v", err)
			}
			if len(scopes) != tc.wantScopes {
				t.Fatalf("scopes = %d, want %d", len(scopes), tc.wantScopes)
			}
		})
	}
}

func mockPool(t *testing.T) *sql.DB {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	_ = mock
	return db
}
