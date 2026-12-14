//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"testing"
)

// A5 (13/30 section 7): review gate — reviewer list, first-cast-decides
// settlement, reject advances rounds, exhaustion escalates to an admin.
func TestTaskReviewGateA5(t *testing.T) {
	ts, _ := newACLTaskHTTP(t)
	const myTeam, otherTeam = "01ARZ3NDEKTSV4RRFFQ69G5FAW", "01ARZ3NDEKTSV4RRFFQ69G5FAZ"
	admin := aclHeaders("system", "controller", "")
	jm := func(v any) string { b, _ := json.Marshal(v); return string(b) }

	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks",
		jm(map[string]any{"title": "gate task", "team_id": myTeam, "standalone": true}), aclHeaders("worker", "w1", myTeam))
	if code != http.StatusCreated {
		t.Fatalf("create = %d %v", code, body)
	}
	id, _ := body["id"].(string)

	code, body = httpJSON(t, http.MethodPut, ts.URL+"/api/v1/tasks/"+id+"/review-gate",
		jm(map[string]any{"reviewers": []any{map[string]any{"type": "human", "id": "u1"}, map[string]any{"type": "human", "id": "u2"}}, "max_review_rounds": 2}), aclHeaders("worker", "w1", myTeam))
	if code != http.StatusOK {
		t.Fatalf("configure = %d %v", code, body)
	}
	if body["review_status"] != "none" || body["max_review_rounds"] != float64(2) || len(body["reviewers"].([]any)) != 2 {
		t.Fatalf("configured view = %v", body)
	}

	if code, _ = httpJSON(t, http.MethodPut, ts.URL+"/api/v1/tasks/"+id+"/review-gate",
		jm(map[string]any{"reviewers": []any{}, "max_review_rounds": 2}), aclHeaders("worker", "w1", myTeam)); code != http.StatusBadRequest {
		t.Fatalf("empty reviewers = %d, want 400", code)
	}
	if code, _ = httpJSON(t, http.MethodPut, ts.URL+"/api/v1/tasks/"+id+"/review-gate",
		jm(map[string]any{"reviewers": []any{map[string]any{"type": "human", "id": "u1"}}, "max_review_rounds": 99}), aclHeaders("worker", "w1", myTeam)); code != http.StatusBadRequest {
		t.Fatalf("bad budget = %d, want 400", code)
	}

	// 4. stranger team cannot configure (scope denial -> 404).
	if code, _ = httpJSON(t, http.MethodPut, ts.URL+"/api/v1/tasks/"+id+"/review-gate",
		jm(map[string]any{"reviewers": []any{map[string]any{"type": "human", "id": "u1"}}, "max_review_rounds": 1}), aclHeaders("worker", "w9", otherTeam)); code != http.StatusNotFound {
		t.Fatalf("stranger configure = %d, want 404", code)
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/review-gate/start", "", aclHeaders("worker", "w1", myTeam))
	if code != http.StatusOK || body["review_status"] != "in_review" || body["review_round"] != float64(1) {
		t.Fatalf("start = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/"+id+"/review-gate", "", aclHeaders("worker", "w2", myTeam))
	if code != http.StatusOK || len(body["votes"].([]any)) != 0 {
		t.Fatalf("gate get = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/"+id, "", aclHeaders("worker", "w2", myTeam))
	if code != http.StatusOK || body["review_status"] != "in_review" || body["review_round"] != float64(1) {
		t.Fatalf("task view gate = %d %v", code, body)
	}

	if code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/review-gate/votes",
		jm(map[string]any{"verdict": "approve"}), aclHeaders("worker", "w2", myTeam)); code != http.StatusForbidden {
		t.Fatalf("non-reviewer vote = %d, want 403", code)
	}
	if code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/review-gate/votes",
		jm(map[string]any{"verdict": "maybe"}), aclHeaders("human", "u1", myTeam)); code != http.StatusBadRequest {
		t.Fatalf("bad verdict = %d, want 400", code)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/review-gate/votes",
		jm(map[string]any{"verdict": "approve", "note": "looks good"}), aclHeaders("human", "u1", myTeam))
	if code != http.StatusOK || body["review_status"] != "approved" {
		t.Fatalf("approve = %d %v", code, body)
	}
	if code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/review-gate/votes",
		jm(map[string]any{"verdict": "reject"}), aclHeaders("human", "u2", myTeam)); code != http.StatusConflict {
		t.Fatalf("post-settle vote = %d, want 409", code)
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks",
		jm(map[string]any{"title": "gate task 2", "team_id": myTeam, "standalone": true}), aclHeaders("worker", "w1", myTeam))
	id2, _ := body["id"].(string)
	code, _ = httpJSON(t, http.MethodPut, ts.URL+"/api/v1/tasks/"+id2+"/review-gate",
		jm(map[string]any{"reviewers": []any{map[string]any{"type": "human", "id": "u1"}, map[string]any{"type": "human", "id": "u2"}}, "max_review_rounds": 2}), admin)
	if code != http.StatusOK {
		t.Fatalf("configure 2 = %d", code)
	}
	for round, voter := range []string{"u1", "u2"} {
		code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id2+"/review-gate/start", "", aclHeaders("worker", "w1", myTeam))
		if code != http.StatusOK || body["review_status"] != "in_review" || body["review_round"] != float64(round+1) {
			t.Fatalf("start round %d = %d %v", round+1, code, body)
		}
		code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id2+"/review-gate/votes",
			jm(map[string]any{"verdict": "reject"}), aclHeaders("human", voter, myTeam))
		if code != http.StatusOK || body["review_status"] != "rejected" {
			t.Fatalf("reject round %d = %d %v", round+1, code, body)
		}
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id2+"/review-gate/start", "", aclHeaders("worker", "w1", myTeam))
	if code != http.StatusOK || body["review_status"] != "escalated" || body["review_round"] != float64(3) {
		t.Fatalf("escalate = %d %v", code, body)
	}
	if code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id2+"/review-gate/votes",
		jm(map[string]any{"verdict": "approve"}), aclHeaders("human", "u1", myTeam)); code != http.StatusConflict {
		t.Fatalf("vote on escalated = %d, want 409", code)
	}
	if code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id2+"/review-gate/decide",
		jm(map[string]any{"verdict": "approve"}), aclHeaders("human", "u1", myTeam)); code != http.StatusForbidden {
		t.Fatalf("non-admin decide = %d, want 403", code)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id2+"/review-gate/decide",
		jm(map[string]any{"verdict": "approve"}), admin)
	if code != http.StatusOK || body["review_status"] != "approved" {
		t.Fatalf("admin decide = %d %v", code, body)
	}

	// 8. admin bypass vote on a fresh gate (not on the list).
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks",
		jm(map[string]any{"title": "gate task 3", "team_id": myTeam, "standalone": true}), aclHeaders("worker", "w1", myTeam))
	id3, _ := body["id"].(string)
	code, _ = httpJSON(t, http.MethodPut, ts.URL+"/api/v1/tasks/"+id3+"/review-gate",
		jm(map[string]any{"reviewers": []any{map[string]any{"type": "human", "id": "u1"}}, "max_review_rounds": 1}), admin)
	if code != http.StatusOK {
		t.Fatalf("configure 3 = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id3+"/review-gate/start", "", aclHeaders("worker", "w1", myTeam))
	if code != http.StatusOK {
		t.Fatalf("start 3 = %d", code)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id3+"/review-gate/votes",
		jm(map[string]any{"verdict": "reject", "note": "admin override"}), admin)
	if code != http.StatusOK || body["review_status"] != "rejected" {
		t.Fatalf("admin bypass vote = %d %v", code, body)
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks",
		jm(map[string]any{"title": "no gate", "team_id": myTeam, "standalone": true}), aclHeaders("worker", "w1", myTeam))
	id4, _ := body["id"].(string)
	if code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id4+"/review-gate/start", "", aclHeaders("worker", "w1", myTeam)); code != http.StatusConflict {
		t.Fatalf("start unconfigured = %d, want 409 %v", code, body)
	}

	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/"+id2+"/review-gate", "", aclHeaders("worker", "w1", myTeam))
	if code != http.StatusOK {
		t.Fatalf("gate get 2 = %d", code)
	}
	votes := body["votes"].([]any)
	if len(votes) != 2 {
		t.Fatalf("votes = %v, want 2 casts", votes)
	}
	v0, v1 := votes[0].(map[string]any), votes[1].(map[string]any)
	if v0["verdict"] != "reject" || v1["verdict"] != "reject" || v0["round"] != float64(1) || v1["round"] != float64(2) {
		t.Fatalf("vote rounds = %v", votes)
	}
}
