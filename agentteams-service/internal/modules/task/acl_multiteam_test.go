package task

import "testing"

func TestEvaluateMultiTeamHighestGrant(t *testing.T) {
	acl := &ProjectACL{
		Members: map[string]string{"h-direct": "reader"},
		Teams:   map[string]string{"team-ro": "ro", "team-rw": "rw"},
	}
	multi := Caller{ActorType: "human", ActorID: "h1", TeamUID: "team-ro,team-rw"}
	if got := Evaluate(acl, multi); got != AccessWrite {
		t.Fatalf("multi-team Evaluate = %v, want write", got)
	}
	if got := EffectiveRole(acl, multi); got != "contributor" {
		t.Fatalf("multi-team EffectiveRole = %q, want contributor", got)
	}
	direct := Caller{ActorType: "human", ActorID: "h-direct", TeamUID: "team-ro,team-rw"}
	if got := Evaluate(acl, direct); got != AccessRead {
		t.Fatalf("direct row must override team max, got %v", got)
	}
}
