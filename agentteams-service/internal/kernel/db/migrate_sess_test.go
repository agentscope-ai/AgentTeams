package db

import (
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

func TestSessMigrationsEmbedded(t *testing.T) {
	files, err := migrations.SQLFiles(migrations.SessSQL, "sess")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"0001-sessions.sql", "0002-session-events.sql", "0003-session-handoffs.sql",
		"0004-session-gaps.sql", "0005-session-grants.sql", "0006-session-blobs.sql",
		"0007-session-outbox.sql", "0008-session-deletions.sql",
	}
	if len(files) != len(want) {
		t.Fatalf("sess files = %v, want %v", files, want)
	}
	for i := range want {
		if files[i] != want[i] {
			t.Errorf("sess[%d] = %q, want %q", i, files[i], want[i])
		}
		if !migrationFile.MatchString(files[i]) {
			t.Errorf("sess file %q does not match NNNN-<slug>.sql", files[i])
		}
		if _, err := migrations.SQL(migrations.SessSQL, "sess", files[i]); err != nil {
			t.Errorf("read %s: %v", files[i], err)
		}
	}
}
