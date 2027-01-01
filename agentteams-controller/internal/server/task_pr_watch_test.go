package server

import (
	"context"
	"testing"
)

func TestPRWatchTeamScopedComparison(t *testing.T) {
	t.Setenv("AGENTTEAMS_PR_WATCH_ROUTES", `{"*":{"org/repo":"public"},"alpha":{"org/private":"private"}}`)
	rows := map[string]any{
		"get":          map[string]any{"head": map[string]any{"sha": "v1"}, "state": "open", "draft": true, "mergeable_state": "blocked"},
		"get_comments": []any{}, "get_reviews": []any{},
		"get_review_comments": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "review_threads": []any{}},
		"get_check_runs":      map[string]any{"total_count": float64(0), "check_runs": []any{}},
		"get_status":          map[string]any{"sha": "v1", "total_count": float64(0), "statuses": []any{}},
	}
	h := TaskHandler{prRead: func(ctx context.Context, route, owner, repo string, n int) (map[string]any, error) {
		if route != "public" || owner != "org" || repo != "Repo" || (n != 12 && n != 13) {
			t.Errorf("unexpected read %s/%s", owner, repo)
		}
		return rows, nil
	}}
	watch := map[string]any{"goal": "https://github.com/org/Repo/pull/12，https://github.com/org/Repo/pull/13"}
	check := func(complete, same bool) {
		t.Helper()
		h.observePRs(t.Context(), "beta", watch, "delivery")
		p := object(watch["pullRequests"])
		if p["complete"] != complete || (p["unchanged"] == true) != same {
			t.Fatalf("unexpected snapshot %v", p)
		}
	}
	check(true, false)
	check(true, true)
	rows["get_comments"] = []any{map[string]any{"id": 1, "body": "fix me"}}
	check(true, false)
	check(true, true)
	object(rows["get"])["mergeable_state"] = "dirty"
	check(true, false)
	object(rows["get_check_runs"])["total_count"] = float64(1)
	check(false, false)
	object(rows["get_check_runs"])["check_runs"] = []any{map[string]any{"conclusion": "failure"}}
	check(true, false)
	object(rows["get_status"])["sha"] = "v0"
	check(false, false)
	object(rows["get_status"])["sha"] = "v1"
	watch["goal"] = "https://github.com/org/private/pull/12"
	check(false, false)
}
