package task

import (
	"encoding/json"
	"testing"
)

func TestNextGateStatus(t *testing.T) {
	cases := []struct {
		round, max int
		wantNext   int
		wantStatus string
	}{
		{0, 3, 1, ReviewInReview},
		{1, 3, 2, ReviewInReview},
		{2, 3, 3, ReviewInReview},
		{3, 3, 4, ReviewEscalated},
		{0, 1, 1, ReviewInReview},
		{1, 1, 2, ReviewEscalated},
	}
	for _, c := range cases {
		gotNext, gotStatus := nextGateStatus(c.round, c.max)
		if gotNext != c.wantNext || gotStatus != c.wantStatus {
			t.Errorf("nextGateStatus(%d, %d) = (%d, %s), want (%d, %s)",
				c.round, c.max, gotNext, gotStatus, c.wantNext, c.wantStatus)
		}
	}
}

func TestInReviewerList(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		typ  string
		id   string
		want bool
	}{
		{"match type+id", "[{\"type\":\"human\",\"id\":\"u1\"}]", "human", "u1", true},
		{"id match, empty caller type", "[{\"type\":\"human\",\"id\":\"u1\"}]", "", "u1", true},
		{"type mismatch", "[{\"type\":\"agent\",\"id\":\"u1\"}]", "human", "u1", false},
		{"id not listed", "[{\"type\":\"human\",\"id\":\"u2\"}]", "human", "u1", false},
		{"empty id", "[{\"type\":\"human\",\"id\":\"u1\"}]", "human", "", false},
		{"empty list", "[]", "human", "u1", false},
		{"malformed", "not-json", "human", "u1", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := inReviewerList(json.RawMessage(c.raw), c.typ, c.id); got != c.want {
				t.Errorf("inReviewerList = %v, want %v", got, c.want)
			}
		})
	}
}
