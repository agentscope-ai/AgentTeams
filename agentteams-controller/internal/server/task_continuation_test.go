package server

import (
	"encoding/json"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestContinuationFollowsLeaderReply(t *testing.T) {
	h, _, _, _ := taskPlanFixture(t)
	e := coordinationEvent{Kind: "task_assigned", ActorRole: authpkg.RoleTeamLeader, MainTaskID: "main", Actor: "@lead:test", ActorName: "lead-cr", RoomID: "!planned:test", RecipientName: "writer", TaskID: "child", ID: "delivery"}
	child := map[string]any{"continuation_id": "round"}
	main := map[string]any{"task_plan_amendments": map[string]any{"round": map[string]any{"run_id": "turn"}}}
	for _, tc := range []struct {
		name, sender, run                string
		progress, expired, allow, notice bool
	}{
		{"preview", "@lead:test", "turn", true, false, false, false},
		{"different run", "@lead:test", "other", false, false, false, false},
		{"wrong actor", "@other:test", "turn", false, false, false, false},
		{"final", "@lead:test", "turn", false, false, true, false},
		{"timeout", "@lead:test", "other", false, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := false
			mx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					json.NewEncoder(w).Encode(map[string]any{"chunk": []any{map[string]any{"type": "m.room.message", "event_id": "$final", "sender": tc.sender, "content": map[string]any{"msgtype": "m.text", "org.agentteams.progress_only": tc.progress, "org.agentteams.run_id": tc.run}}}})
					return
				}
				if !strings.HasSuffix(r.URL.Path, "/continuation-delivery") {
					t.Error(r.URL.Path)
				}
				sent = true
				w.Write([]byte(`{"event_id":"$notice"}`))
			}))
			defer mx.Close()
			h.coordination.deps.MatrixConfig.ServerURL = mx.URL
			created := time.Now()
			if tc.expired {
				created = created.Add(-time.Minute)
			}
			if ok := h.coordination.continuationAnnounced(t.Context(), e, main, child, created); ok != tc.allow || sent != tc.notice {
				t.Fatalf("allow=%v sent=%v", ok, sent)
			}
		})
	}
}
