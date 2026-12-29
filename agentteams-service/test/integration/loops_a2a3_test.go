//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// A2/A3 integration gate (13/30 sections 4/5) — Persist era. Loop writes are
// frozen (design §2: create, resume and manual trigger answer 410 Gone), so
// the former write-flow assertions (HTTP creation, manual trigger outbox,
// occurrence accepted -> delivered -> answered) no longer apply; the write
// contract is pinned by TestLoopsWriteFrozen. This gate keeps the frozen HTTP
// contract checked against a real DB and verifies that pre-existing plans are
// still drained read-only with A1-style scope ACL.
func TestLoopPlanA2A3(t *testing.T) {
	ctx := context.Background()
	ts, s := newACLTaskHTTP(t)
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }

	jm := func(v map[string]any) string {
		b, _ := json.Marshal(v)
		return string(b)
	}
	do := func(method, path, body string, headers map[string]string) (int, string) {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, ts.URL+path, rd)
		if err != nil {
			t.Fatalf("request %s %s: %v", method, path, err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return res.StatusCode, string(raw)
	}

	h1 := aclHeaders("human", "h1", "")
	h2 := aclHeaders("human", "h2", "")
	h1TeamA := aclHeaders("human", "h1", "teamA")
	h3TeamB := aclHeaders("human", "h3", "teamB")
	admin := map[string]string{"X-Atf-Actor-Type": "system", "X-Atf-Actor": "svc-admin"}

	// Seed plans through the Store: HTTP creation is frozen. A2 identity is
	// still pinned at the data layer: an independent plan is owned by its
	// creator with no project/team scope; a team plan is likewise owned by
	// the creating human; the dispatch target lands in the target columns.
	plan, err := s.CreateLoop(ctx, &task.Loop{Name: "plan-h1"}, task.Actor{Type: "human", ID: "h1"})
	if err != nil {
		t.Fatalf("seed independent plan: %v", err)
	}
	if plan.OwnerType != "user" || plan.OwnerID != "h1" {
		t.Fatalf("independent plan owner = %s/%s, want user/h1", plan.OwnerType, plan.OwnerID)
	}
	if plan.ProjectUID != "" || plan.TeamUID != "" {
		t.Fatalf("independent plan scope = project %q team %q, want empty", plan.ProjectUID, plan.TeamUID)
	}
	teamPlan, err := s.CreateLoop(ctx, &task.Loop{Name: "plan-teamA", TeamUID: "teamA"}, task.Actor{Type: "human", ID: "h1"})
	if err != nil {
		t.Fatalf("seed team plan: %v", err)
	}
	// 13/30 section 4.2: the owner is the creator, not the team.
	if teamPlan.OwnerType != "user" || teamPlan.OwnerID != "h1" {
		t.Fatalf("team plan owner = %s/%s, want user/h1", teamPlan.OwnerType, teamPlan.OwnerID)
	}
	targetPlan, err := s.CreateLoop(ctx, &task.Loop{
		Name: "plan-target", TeamUID: "teamA",
		TargetKind: "worker", TargetID: "worker-9", TargetRoomID: "!room:mx",
		SenderType: "agent", SenderID: "agent-1", Prompt: "check the board",
	}, task.Actor{Type: "system", ID: "svc-admin"})
	if err != nil {
		t.Fatalf("seed target plan: %v", err)
	}
	if targetPlan.TargetKind != "worker" || targetPlan.Prompt != "check the board" ||
		targetPlan.OwnerType != "system" || targetPlan.OwnerID != "svc-admin" {
		t.Fatalf("target plan fields = %+v", targetPlan)
	}

	// Frozen write contract (design §2): create, resume and manual trigger
	// answer 410 Gone with the loops_frozen code.
	for _, tc := range []struct{ name, path, body string }{
		{"create", "/api/v1/loops", jm(map[string]any{"name": "plan-new"})},
		{"resume", "/api/v1/loops/" + plan.ID + "/resume", ""},
		{"trigger", "/api/v1/loops/" + targetPlan.ID + "/trigger", ""},
	} {
		code, body := do(http.MethodPost, tc.path, tc.body, admin)
		if code != http.StatusGone || !strings.Contains(body, "loops_frozen") {
			t.Fatalf("%s = %d body=%s, want 410 loops_frozen", tc.name, code, body)
		}
	}

	// GET /loops is A1-scoped: h2 never sees h1's independent plan.
	if code, body := do(http.MethodGet, "/api/v1/loops", "", h2); code != http.StatusOK || strings.Contains(body, plan.ID) {
		t.Fatalf("h2 list = %d body=%s (must not contain h1 plan)", code, body)
	}
	if code, body := do(http.MethodGet, "/api/v1/loops", "", h1); code != http.StatusOK || !strings.Contains(body, plan.ID) {
		t.Fatalf("h1 list = %d body=%s (must contain own plan)", code, body)
	}
	// single read of a foreign independent plan is a 404 (existence hidden).
	if code, _ := do(http.MethodGet, "/api/v1/loops/"+plan.ID, "", h2); code != http.StatusNotFound {
		t.Fatalf("h2 get h1 plan = %d, want 404", code)
	}
	if code, body := do(http.MethodGet, "/api/v1/loops/"+plan.ID, "", h1); code != http.StatusOK || !strings.Contains(body, "plan-h1") {
		t.Fatalf("h1 get own plan = %d body=%s", code, body)
	}
	// a foreign team never sees the team plan (404); the owning team does.
	if code, _ := do(http.MethodGet, "/api/v1/loops/"+teamPlan.ID, "", h3TeamB); code != http.StatusNotFound {
		t.Fatalf("foreign team plan read = %d, want 404", code)
	}
	if code, _ := do(http.MethodGet, "/api/v1/loops/"+teamPlan.ID, "", h2); code != http.StatusNotFound {
		t.Fatalf("teamless read of team plan = %d, want 404", code)
	}
	if code, _ := do(http.MethodGet, "/api/v1/loops/"+teamPlan.ID, "", h1TeamA); code != http.StatusOK {
		t.Fatalf("owning team plan read = %d, want 200", code)
	}

	// Frozen writes produced no occurrences and no execution tasks.
	if occs, err := s.ListOccurrences(ctx, targetPlan.ID, "", 10); err != nil || len(occs) != 0 {
		t.Fatalf("occurrences after frozen writes = %+v %v, want none", occs, err)
	}
	if occs, err := s.ListOccurrences(ctx, plan.ID, "", 10); err != nil || len(occs) != 0 {
		t.Fatalf("occurrences after frozen resume = %+v %v, want none", occs, err)
	}
}
