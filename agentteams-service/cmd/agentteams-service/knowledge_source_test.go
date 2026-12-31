package main

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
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
		wantName    string
		wantScopes  int
	}{
		{name: "default is the honest not-wired source", wantName: "unwired"},
		{name: "fixture env loads the reference projection", fixturePath: fixture, wantName: "memory", wantScopes: 8},
		{name: "backend=fixture serves the empty reference catalog", backend: "fixture", wantName: "memory", wantScopes: 0},
		{name: "unreadable fixture falls back to not-wired", fixturePath: "/nonexistent/knowledge-fixture.json", wantName: "unwired"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.fixturePath != "" {
				t.Setenv("AGENTTEAMS_SERVICE_KNOWLEDGE_FIXTURE", tc.fixturePath)
			}
			if tc.backend != "" {
				t.Setenv("AGENTTEAMS_SERVICE_KNOWLEDGE_BACKEND", tc.backend)
			}
			source := knowledgeSourceFromEnv(discardLogger())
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

