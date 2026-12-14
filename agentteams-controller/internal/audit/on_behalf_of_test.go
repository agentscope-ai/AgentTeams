package audit

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

func TestRecordStampsOnBehalfOfFromCallerContext(t *testing.T) {
	sc := ossfake.NewMemory()
	c := newTestClient(t, sc)
	ctx := context.WithValue(context.Background(), authpkg.CallerKeyForTest(), &authpkg.CallerIdentity{
		Role:       authpkg.RoleExternalAgent,
		Username:   "assistant",
		OwnerHuman: "alice",
		OnBehalfOf: "alice",
		Teams:      []string{"team-a"},
	})
	when := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	c.Record(ctx, Event{
		Who:    "assistant",
		Role:   authpkg.RoleExternalAgent,
		When:   when,
		Target: "task-1",
		Action: "task_progress",
	})
	data, err := sc.GetObject(context.Background(), "audit/2026-12-14.jsonl")
	if err != nil {
		t.Fatalf("read audit object: %v", err)
	}
	var got Event
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode event: %v", err)
	}
	if got.Who != "assistant" || got.Role != authpkg.RoleExternalAgent || got.OnBehalfOf != "alice" {
		t.Fatalf("audit actor = who=%q role=%q on_behalf_of=%q, want assistant/external-agent/alice", got.Who, got.Role, got.OnBehalfOf)
	}
}
